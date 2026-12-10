#!/usr/bin/env python3
"""P5 of ply-inbox-v2: response times of real process calls.

With 500 conversations and 50 000 messages, plus one conversation with
10 000 messages, run each operation 200 times as its own ply process and
report p50 and p99. Writes are measured in the ordinary conversations and
again in the large one; the reader's start is measured as changes --from-end
and the first page of message list without --conversation. The log is never
replayed whole. Fail when changes without news
or changes --from-end has p99 over 100 ms, or a write or the first page of
the list over 300 ms.

Usage: inbox_v2_acceptance.py <work-directory> <ply> <inboxv2seed>
The work directory must be empty; everything is written below it.
"""

import json
import math
import os
import subprocess
import sys
import time

CONVERSATIONS, MESSAGES, CALLS = 500, 100, 200
LARGE, LARGE_MESSAGES = CONVERSATIONS + 1, 10_000
CHANGES_LIMIT_MS, WRITE_LIMIT_MS = 100.0, 300.0
PROJECT, OWNER = "p", "owner-1"


def conversation(i):
    return "conv_%032x" % i


def message(i):
    return "msg_%032x" % i


class Ply:
    def __init__(self, binary, workspace, env):
        self.binary, self.workspace, self.env = binary, workspace, env

    def run(self, *args, stdin=None):
        command = [self.binary, "inbox", *args, "--workspace", self.workspace, "--project", PROJECT, "--owner", OWNER, "--format", "json"]
        started = time.perf_counter()
        done = subprocess.run(command, input=stdin, capture_output=True, text=True, env=self.env, cwd=self.workspace)
        elapsed = (time.perf_counter() - started) * 1000
        if done.returncode != 0:
            sys.exit("ply %s failed: %s %s" % (" ".join(args), done.stdout.strip(), done.stderr.strip()))
        return json.loads(done.stdout), elapsed


def percentile(values, p):
    ordered = sorted(values)
    return ordered[max(0, math.ceil(p / 100 * len(ordered)) - 1)]


def main():
    if len(sys.argv) != 4:
        sys.exit(__doc__)
    work, binary, seed = (os.path.abspath(a) for a in sys.argv[1:])
    if os.listdir(work):
        sys.exit("work directory is not empty")
    home, workspace = os.path.join(work, "home"), os.path.join(work, "workspace")
    for path in (home, os.path.join(workspace, "p", "app")):
        os.makedirs(path)
    env = {"PATH": os.environ["PATH"], "HOME": home, "TMPDIR": os.environ["TMPDIR"], "LC_ALL": "C",
           "XDG_CONFIG_HOME": os.path.join(home, ".config"), "XDG_STATE_HOME": os.path.join(home, ".local", "state"),
           "XDG_CACHE_HOME": os.path.join(home, ".cache"), "XDG_DATA_HOME": os.path.join(home, ".local", "share")}
    subprocess.run([binary, "workspace", "init"], cwd=workspace, env=env, check=True, capture_output=True)
    with open(os.path.join(workspace, "ply-workspace.json"), "w") as f:
        json.dump({"format_version": 1, "projects": [{"id": PROJECT, "name": "P", "wrapper": "p", "repos": [{"id": "p-app", "path": "p/app"}]}]}, f)

    ply = Ply(binary, workspace, env)
    # Find the Inbox directory through ply itself, then seed it.
    first, _ = ply.run("follow", "list")
    assert not first["initialized"], first
    inbox = os.path.join(workspace, "p", "data", "inbox")
    print("seeding %d conversations with %d messages each ..." % (CONVERSATIONS, MESSAGES), flush=True)
    started = time.perf_counter()
    subprocess.run([seed, inbox, PROJECT, OWNER, "1", str(CONVERSATIONS), str(MESSAGES)], env=env, check=True)
    subprocess.run([seed, inbox, PROJECT, OWNER, str(LARGE), "1", str(LARGE_MESSAGES)], env=env, check=True)
    print("seeded in %.0f s" % (time.perf_counter() - started), flush=True)
    listed, _ = ply.run("message", "list", "--conversation", conversation(CONVERSATIONS), "--limit", "1")
    assert listed["total_count"] == MESSAGES, listed["total_count"]
    listed, _ = ply.run("message", "list", "--conversation", conversation(LARGE), "--limit", "1")
    assert listed["total_count"] == LARGE_MESSAGES, listed["total_count"]

    # Start as a reader does: the cursor from the end, then every conversation.
    total = CONVERSATIONS * MESSAGES + LARGE_MESSAGES
    end, _ = ply.run("changes", "--from-end")
    cursor = end["next_cursor"]
    assert cursor and not end["changes"], end
    listed, _ = ply.run("message", "list", "--limit", "50")
    assert listed["total_count"] == total and len(listed["items"]) == 50 and not listed["invalid"], listed["total_count"]

    times = {}

    def measure(name, args_of, check):
        times[name] = []
        for i in range(CALLS):
            args, stdin = args_of(i)
            result, elapsed = ply.run(*args, stdin=stdin)
            check(result)
            times[name].append(elapsed)

    def no_news(result):
        assert not result["changes"] and result["next_cursor"] == cursor, result

    def effect(*wanted):
        def check(result):
            assert result["effect"] in wanted, result
        return check

    def new_message(i, conversation_number=None):
        number = conversation_number or i % CONVERSATIONS + 1
        request = {"kind": "InboxMessagePutRequest@2", "conversation_id": conversation(number), "message_id": message(20_000_000 + i),
                   "direction": "owner", "sent_at_utc": "2026-12-10T12:00:00Z", "title": None, "text": "Ny melding %d" % i,
                   "answer_source": None, "provider": None, "write_kind": "live"}
        return ["message", "put", "--file", "-"], json.dumps(request)

    # Seeded message m of conversation c is msg c*1000+m+1; even m is an owner message.
    def owner_message(i):
        return ["--conversation", conversation(i + 1), "--message", message(i * 1000 + 1)]

    def agent_message(i):
        return ["--conversation", conversation(i + 1), "--message", message(i * 1000 + 2)]

    measure("changes without news", lambda i: (["changes", "--after", cursor, "--limit", "100"], None), no_news)
    measure("changes from end", lambda i: (["changes", "--from-end"], None), no_news)

    def first_page(result):
        assert result["total_count"] == total and len(result["items"]) == 50 and result["conversation_id"] is None, result["total_count"]
    measure("message list, all", lambda i: (["message", "list", "--limit", "50"], None), first_page)
    measure("message put", new_message, effect("created"))
    measure("event put", lambda i: (["event", "put", *owner_message(i), "--number", "1", "--state", "submit_attempting",
                                     "--occurred-at", "2026-12-10T12:00:01Z", "--write-kind", "live"], None), effect("created"))
    measure("message mark", lambda i: (["message", "mark", *agent_message(i), "--value", "read"], None), effect("marked"))
    # In the large conversation: message m is msg (LARGE-1)*1000+m+1; even m is an owner message.
    large_base = (LARGE - 1) * 1000
    measure("large message put", lambda i: new_message(i + CALLS, LARGE), effect("created"))
    measure("large event put", lambda i: (["event", "put", "--conversation", conversation(LARGE), "--message", message(large_base + 2 * i + 1),
                                           "--number", "1", "--state", "submit_attempting", "--occurred-at", "2026-12-10T12:00:01Z",
                                           "--write-kind", "live"], None), effect("created"))
    measure("large message mark", lambda i: (["message", "mark", "--conversation", conversation(LARGE), "--message", message(large_base + 2 * i + 2),
                                              "--value", "read"], None), effect("marked"))
    measure("follow add", lambda i: (["follow", "add", "--conversation", conversation(i + 1)], None), effect("changed"))
    measure("follow label", lambda i: (["follow", "label", "--conversation", conversation(i + 1), "--label", "agent-%d" % i], None), effect("changed"))
    order = [conversation(i + 1) for i in range(CALLS)]
    measure("follow set", lambda i: (["follow", "set", *[a for c in (order[i:] + order[:i]) for a in ("--conversation", c)]], None), effect("changed", "unchanged"))
    measure("follow remove", lambda i: (["follow", "remove", "--conversation", conversation(i + 1)], None), effect("changed"))

    failed = False
    print("%-22s %8s %8s %8s %8s" % ("operation", "p50 ms", "p99 ms", "max ms", "limit"))
    for name, values in times.items():
        limit = CHANGES_LIMIT_MS if name.startswith("changes") else WRITE_LIMIT_MS
        p99 = percentile(values, 99)
        over = p99 > limit
        failed = failed or over
        print("%-22s %8.1f %8.1f %8.1f %8.0f%s" % (name, percentile(values, 50), p99, max(values), limit, "  OVER" if over else ""))
    load = os.getloadavg()
    print("load average %.2f %.2f %.2f on %d cores" % (load[0], load[1], load[2], os.cpu_count()))
    if failed:
        sys.exit("FAIL: p99 over the limit")
    print("PASS")


if __name__ == "__main__":
    main()
