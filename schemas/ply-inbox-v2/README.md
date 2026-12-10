# Ply Inbox producer contract v2 (`inbox_v2`)

The conversations of one owner in one registered project: messages in both
directions, delivery events, read marks of agent messages, the ordered list
of followed conversations with their last seen names, and one change log.
Mode `inbox_v2`, `schema_version: 2`. Ply stores and checks form; the caller
(plyapp-server) owns the meaning of states. v1 (`ply-inbox-v1`) is unchanged
beside it and shares its lock.

`ply capabilities --format json` advertises the commands in the always-present
top-level array `inbox_v2_extensions` (`capabilities-excerpt.json`). Treat a
missing entry or another decoder version as `source_unavailable`.

| Command | Result |
| --- | --- |
| `ply inbox message put --file <f\|->` | `InboxMessagePutResult@2` |
| `ply inbox message show --conversation --message` | `InboxItem@2` |
| `ply inbox message list [--conversation] [--limit 1-50] [--cursor]` | `InboxList@2` |
| `ply inbox message mark --conversation --message --value read\|unread` | `InboxMarkResult@2` |
| `ply inbox event put --conversation --message --number --state --occurred-at --write-kind` | `InboxEventPutResult@2` |
| `ply inbox follow list` | `InboxFollowList@2` |
| `ply inbox follow add\|remove --conversation` | `InboxFollowResult@2` |
| `ply inbox follow set [--conversation]...` | `InboxFollowResult@2` |
| `ply inbox follow label --conversation --label` | `InboxFollowResult@2` |
| `ply inbox changes [--after <cursor>] [--limit 1-500]` or `--from-end` | `InboxChanges@2` |

Every command takes `--project`, `--owner`, `--format text|json` and the
inherited `--workspace`. With `--format json` a failure is `InboxError@2` on
stdout with exit code 1. The Project is resolved from the workspace's project
metadata only.

## Starting a reader

1. `changes --from-end`: keep its `next_cursor` (empty while nothing has been
   written).
2. `follow list`.
3. `message list` without `--conversation`, page by page with `--cursor`.
4. Follow `changes --after` from the cursor of step 1.

A write between steps 1 and 3 can come twice, in the list and in changes;
apply changes by key. Replaying `changes` from the empty cursor reads the
whole log and is not the way to start.

## Fixtures

Every file except `message-put-request.json` is produced by the real store
with a fixed clock and log ID (`go test ./internal/inbox ./cmd`), and the tests
decode each one back with the production types:

| File | Content |
| --- | --- |
| `message-put-request.json` | `InboxMessagePutRequest@2` of an owner message |
| `message.json` | stored `InboxMessage@2`; its `payload_sha256` is the golden RFC 8785 vector |
| `message-put-result.json`, `agent-message-put-result.json` | `InboxMessagePutResult@2` of an owner and an agent message |
| `event-put-result.json` | `InboxEventPutResult@2` of event 1 |
| `error-conflict.json` | `InboxError@2` of an event with a wrong number |
| `mark.json` | `InboxMarkResult@2` of the first `mark --value read` |
| `item.json` | `InboxItem@2` of the owner message: `read` null, `last_event` set |
| `list.json` | `InboxList@2`, limit 1 of 2, with `next_cursor` |
| `follow-result.json`, `follow-list.json` | after `follow add` and `follow label` |
| `changes.json` | `InboxChanges@2` of everything above from the empty cursor |
| `changes-from-end.json` | `InboxChanges@2` of `changes --from-end`: no changes, `next_cursor` at the end of the log |
| `list-all.json` | `InboxList@2` of `message list` without `--conversation`, limit 1 of 2: `conversation_id` null |
| `changes-invalid.json` | `InboxChanges@2`, limit 2, after the agent message file is gone: one `invalid` entry with `conversation_id` and `message_id`, `more: true` |
| `capabilities-excerpt.json` | the exact `inbox_v2_extensions` array |

## Rules a consumer relies on

- Message identity is (`conversation_id`, `message_id`). Fields of a message:
  `conversation_id`, `message_id`, `direction` (`owner` or `agent`), `text`,
  `sent_at_utc` and `write_kind` (`live` or `import`); an agent message also
  has `title` (null or one line of 1-60 code points), `answer_source` and
  `provider`, which are null for an owner message. There is no agent label:
  the conversation identifies the agent.
- The immutable payload is `InboxPayload@2` = project, owner, identity,
  `direction`, canonical `sent_at_utc` (nine fraction digits), `title`, `text`
  and `answer_source`; `payload_sha256` is `sha256:` + hex SHA-256 of its
  RFC 8785 bytes. `provider` and `write_kind` are first-write metadata.
  `put` gives `created` or `unchanged`, both confirming durable storage; a
  different payload is `inbox_conflict` with `conflicting_fields` and both
  hashes.
- `sent_at_utc` and `occurred_at_utc` are the caller's and may lie in the
  past, so an import with `write_kind: import` keeps the historical time.
  `recorded_at_utc` is when Ply stored it.
- An owner message has no read mark: `read` is null and `mark` is
  `inbox_invalid_arguments`. For an agent message `read` is null only when its
  mark is unreadable; `mark --value unread` then removes the mark file and
  `mark --value read` replaces it. A `read_mark` change has `read` and `marked_at_utc`: the
  time of the stored mark while `read` is true (also when a repeated mark
  changed nothing), and null when `read` is false, since an unread message has
  no mark.
- Events: `--number` is 1 for the first event of a message and one more than
  the last for each next. The same number, state and time as the last is
  `unchanged`; any other number or content is `inbox_conflict`. Ply checks
  only the form of a state, `^[a-z][a-z0-9_]{0,63}$`. The message must exist.
- To resolve `inbox_conflict` on an event, read the message with
  `message show`: `last_event` is the last stored event, and the next number
  is its number plus one. After an interrupted write, `changes` is not the
  answer: the event may be stored before its log line is.
- `follow list` is `initialized: false`, revision 0 and an empty list until
  the first follow write. `add` and `remove` are idempotent, `set` replaces
  the order and keeps the labels of conversations that stay, and `label` sets
  `label` and `labeled_at_utc` of a followed conversation. The revision grows
  only when the list changes. A malformed `follow.json` fails every follow command with
  `inbox_item_invalid` except `set`, which replaces it; its revision is then
  one above the highest follow revision in the log, so it never goes back.
- `changes` returns, in write order, `message`, `event`, `read_mark` and
  `follow` changes after `--after`; the empty cursor starts at the beginning.
  Every accepted write is logged, also an unchanged one, so a reader may get
  the same change twice and applies changes by key. A `follow` change carries
  the follow list as it is when `changes` reads it. A log line that can never
  be used (a missing or malformed file or line) is listed under `invalid` and
  passed; an `invalid` entry has `entry` (`log@<offset>`), `error`, and
  `conversation_id` and `message_id` when the line could be decoded and names
  a message, else null. A line whose file cannot be read now (`inbox_io_error`) ends the page
  before it with `more: true`, so the cursor never passes it; when it is the
  first line, the whole call fails with `inbox_io_error` and the same cursor is
  retried later.
- A message whose event file is malformed is invalid everywhere: `show` fails
  with `inbox_item_invalid`, `message list` and `changes` list it under
  `invalid`. It is never given as a message without events, since that could
  make a sender deliver it again. An event file that cannot be read now
  follows the rule for `inbox_io_error` above. `next_cursor` is always set (the
  empty string while nothing has been written); `more` says another call has
  more. `inbox_cursor_invalid` means the cursor belongs to another or a
  recreated log: start again from the empty cursor.
- `changes` without news reads only the log. `changes --from-end` gives no
  changes and `more: false`, only `next_cursor` after the last complete line;
  it reads the log's header, size and last byte, and the tail only when a line
  is being written. It excludes `--after` (`inbox_invalid_arguments`).
- `message list --conversation` orders one conversation newest first by
  `sent_at_utc`, then message ID descending. Without `--conversation` it lists
  every conversation, newest first by `sent_at_utc`, then message ID and
  conversation ID descending, with `conversation_id` null in the list. Each
  page reads the directory names of every conversation (the file name carries
  the sort key) and only the page's message, event and mark files. A cursor is
  bound to project, owner and the list it came from. In both lists a file or
  directory that cannot be read now fails the whole page with
  `inbox_io_error`; only lasting damage is listed under `invalid`.
- `inbox_busy` and `inbox_io_error` are retryable with the same request; every
  other class is not. `inbox_io_error` again and again on the same cursor in
  `changes`, or on the same page of `message list`, means a file in the store
  must be repaired: Ply never passes it. Workspace project classes pass through.

## Storage

```
<project wrapper>/data/inbox/.lock                  shared with v1
<project wrapper>/data/inbox/<owner>/v2/
    log.jsonl                     header line, then one line per accepted write
    follow.json                   InboxFollow@2, replaced whole
    c/<conv>/m/<time>_<msg>.json  InboxMessage@2, written once
    c/<conv>/e/<msg>.jsonl        the message's InboxEvent@2 lines
    c/<conv>/r/<msg>.json         InboxReadMark@2; present means read
```

Writes hold the lock for at most two seconds; reads take none. A last line
without its line break is a write in progress: readers stop before it and the
next writer cuts it. The data is counted under `inbox` in `ply data usage`.

Nothing here starts, steers or answers agents, sends notifications, or uses
the network.
