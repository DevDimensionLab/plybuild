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

Archive (PLAN-374), with a second owner: 500 conversations with 100 old
messages each, and 2000 active messages in 50 of them, 500 in one and the
rest evenly. The 50 000 old messages are archived in five runs of 10 000
while one thread runs message put and one event put, each call its own ply
process. Fail when message put or event put during the runs has p99 over
300 ms, when the first page of message list afterwards has p99 over 100 ms
over 200 calls, or when a reader's start (changes --from-end, follow list,
name list and every page of message list) takes over 3 s.

Usage: inbox_v2_acceptance.py <work-directory> <ply> <inboxv2seed>
The work directory must be empty; everything is written below it.
"""

import datetime
import json
import math
import os
import subprocess
import sys
import threading
import time

CONVERSATIONS, MESSAGES, CALLS = 500, 100, 200
LARGE, LARGE_MESSAGES = CONVERSATIONS + 1, 10_000
CHANGES_LIMIT_MS, WRITE_LIMIT_MS = 100.0, 300.0
PROJECT, OWNER = "p", "owner-1"

ARCHIVE_OWNER, ARCHIVE_RUNS = "owner-2", 5
# first conversation, conversations, messages in each: 2000 active messages in 50 conversations
ACTIVE = [(1, 1, 500), (2, 30, 31), (32, 19, 30)]
ACTIVE_START, ACTIVE_BASE, PUT_BASE = "2026-12-01T00:00:00Z", 100_000_000, 300_000_000
ARCHIVED_LIST_LIMIT_MS, START_LIMIT_MS, START_READS = 100.0, 3000.0, 5
OLD_START = datetime.datetime(2026, 1, 1, tzinfo=datetime.timezone.utc)


def conversation(i):
    return "conv_%032x" % i


def message(i):
    return "msg_%032x" % i


class Ply:
    def __init__(self, binary, workspace, env, owner):
        self.binary, self.workspace, self.env, self.owner = binary, workspace, env, owner

    def call(self, *args, stdin=None):
        command = [self.binary, "inbox", *args, "--workspace", self.workspace, "--project", PROJECT, "--owner", self.owner, "--format", "json"]
        started = time.perf_counter()
        done = subprocess.run(command, input=stdin, capture_output=True, text=True, env=self.env, cwd=self.workspace)
        return done, (time.perf_counter() - started) * 1000

    def run(self, *args, stdin=None):
        done, elapsed = self.call(*args, stdin=stdin)
        if done.returncode != 0:
            sys.exit("ply %s failed: %s %s" % (" ".join(args), done.stdout.strip(), done.stderr.strip()))
        return json.loads(done.stdout), elapsed

    def error(self, *args):
        done, _ = self.call(*args)
        if done.returncode == 0:
            sys.exit("ply %s succeeded: %s" % (" ".join(args), done.stdout.strip()))
        return json.loads(done.stdout)


def percentile(values, p):
    ordered = sorted(values)
    return ordered[max(0, math.ceil(p / 100 * len(ordered)) - 1)]


def archive(binary, workspace, env, seed, inbox, times, limits):
    """Measures archiving with ARCHIVE_OWNER; returns the lines to print after the table."""
    ply = Ply(binary, workspace, env, ARCHIVE_OWNER)
    old, active = CONVERSATIONS * MESSAGES, sum(count * each for _, count, each in ACTIVE)
    print("seeding %d old and %d active messages for the archive ..." % (old, active), flush=True)
    started = time.perf_counter()
    subprocess.run([seed, inbox, PROJECT, ARCHIVE_OWNER, "1", str(CONVERSATIONS), str(MESSAGES)], env=env, check=True)
    for first, count, each in ACTIVE:
        subprocess.run([seed, inbox, PROJECT, ARCHIVE_OWNER, str(first), str(count), str(each), ACTIVE_START, str(ACTIVE_BASE)], env=env, check=True)
    print("seeded in %.0f s" % (time.perf_counter() - started), flush=True)
    listed, _ = ply.run("message", "list", "--limit", "1")
    assert listed["total_count"] == old + active, listed["total_count"]
    cursor = ply.run("changes", "--from-end")[0]["next_cursor"]

    # Old message m of conversation c was sent c-1 hours and m seconds after OLD_START,
    # so run k of ARCHIVE_RUNS takes the conversations of its fifth of the hours.
    step = CONVERSATIONS // ARCHIVE_RUNS
    cutoffs = [(OLD_START + datetime.timedelta(hours=step * k)).strftime("%Y-%m-%dT%H:%M:%SZ") for k in range(1, ARCHIVE_RUNS + 1)]
    # A message put during the runs is sent just before the last cutoff: it is
    # active when it is put, and a later run archives it, so 2000 stay active.
    put_sent = (OLD_START + datetime.timedelta(hours=step * ARCHIVE_RUNS, seconds=-1)).strftime("%Y-%m-%dT%H:%M:%SZ")
    times["message put, archiving"], times["event put, archiving"] = [], []
    limits["message put, archiving"] = limits["event put, archiving"] = WRITE_LIMIT_MS
    puts, events, lines, failures = [0], [0], [], []

    def writer(target, stop):
        # A failed write (inbox_busy is a starved writer) must fail the run, not only end the thread.
        try:
            target(stop)
        except BaseException as failure:
            failures.append(failure)

    def put_messages(stop):
        while not stop.is_set():
            i = puts[0]
            request = {"kind": "InboxMessagePutRequest@2", "conversation_id": conversation(i % 50 + 1), "message_id": message(PUT_BASE + i),
                       "direction": "owner", "sent_at_utc": put_sent, "title": None, "text": "Ny melding %d" % i,
                       "answer_source": None, "provider": None, "write_kind": "live"}
            result, elapsed = ply.run("message", "put", "--file", "-", stdin=json.dumps(request))
            assert result["effect"] == "created", result
            times["message put, archiving"].append(elapsed)
            puts[0] += 1

    def put_events(stop):
        # Active message m of conversation 1 is msg ACTIVE_BASE+m+1; each gets event 1, then event 2, and so on.
        while not stop.is_set():
            i = events[0]
            result, elapsed = ply.run("event", "put", "--conversation", conversation(1), "--message", message(ACTIVE_BASE + i % 500 + 1),
                                      "--number", str(i // 500 + 1), "--state", "submit_attempting", "--occurred-at", "2026-12-10T12:00:01Z",
                                      "--write-kind", "live")
            assert result["effect"] == "created", result
            times["event put, archiving"].append(elapsed)
            events[0] += 1

    for k, cutoff in enumerate(cutoffs):
        # The run chooses its messages when it starts: the last also takes what was put during the earlier runs.
        expected = old // ARCHIVE_RUNS + (puts[0] if k == ARCHIVE_RUNS - 1 else 0)
        before = (len(times["message put, archiving"]), len(times["event put, archiving"]))
        stop = threading.Event()
        started = time.perf_counter()
        run = subprocess.Popen([binary, "inbox", "archive", "--before", cutoff, "--workspace", workspace, "--project", PROJECT, "--owner", ARCHIVE_OWNER,
                                "--format", "json"], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env, cwd=workspace)
        writers = [threading.Thread(target=writer, args=(target, stop)) for target in (put_messages, put_events)]
        for thread in writers:
            thread.start()
        out, err = run.communicate()
        elapsed = time.perf_counter() - started
        stop.set()
        for thread in writers:
            thread.join()
        if failures:
            sys.exit("a write during archive run %d failed: %s" % (k + 1, failures[0]))
        if run.returncode != 0:
            sys.exit("ply archive failed: %s %s" % (out.strip(), err.strip()))
        result = json.loads(out)
        assert result["archived"] == expected and not result["invalid"], (result, expected)
        lines.append("archive run %d: %d messages in %.1f s, with %d message put and %d event put meanwhile" % (
            k + 1, result["archived"], elapsed, len(times["message put, archiving"]) - before[0], len(times["event put, archiving"]) - before[1]))
    assert min(len(times["message put, archiving"]), len(times["event put, archiving"])) >= CALLS, "fewer than %d writes during the runs" % CALLS
    # What was put during the last run is archived by one more run, without writers.
    swept, _ = ply.run("archive", "--before", cutoffs[-1])
    archived = old + puts[0]
    assert swept["archived"] == archived - old - (expected - old // ARCHIVE_RUNS), swept

    # The log was replaced: the cursor from before the runs is invalid.
    assert ply.error("changes", "--after", cursor)["class"] == "inbox_cursor_invalid"

    def first_page(result):
        assert result["total_count"] == active and len(result["items"]) == 50 and not result["invalid"], result["total_count"]
    name = "message list, %d archived" % archived
    times[name], limits[name] = [], ARCHIVED_LIST_LIMIT_MS
    for _ in range(CALLS):
        result, elapsed = ply.run("message", "list", "--limit", "50")
        first_page(result)
        times[name].append(elapsed)

    # A reader's start: the cursor from the end, follow, names and every active message.
    starts = []
    for _ in range(START_READS):
        started = time.perf_counter()
        ply.run("changes", "--from-end")
        ply.run("follow", "list")
        ply.run("name", "list")
        read, page = 0, ply.run("message", "list", "--limit", "50")[0]
        while True:
            read += len(page["items"])
            if page["next_cursor"] is None:
                break
            page = ply.run("message", "list", "--limit", "50", "--cursor", page["next_cursor"])[0]
        starts.append((time.perf_counter() - started) * 1000)
        assert read == active and not page["invalid"], read
    lines.append("reader start with %d active and %d archived messages: max %.0f ms of %d reads, limit %.0f%s" % (
        active, archived, max(starts), START_READS, START_LIMIT_MS, "  OVER" if max(starts) > START_LIMIT_MS else ""))

    # Nothing is lost: every archived message is in archive list once.
    keys, page = set(), ply.run("archive", "list", "--limit", "50")[0]
    count = 0
    while True:
        assert not page["invalid"], page["invalid"]
        count += len(page["items"])
        keys.update((item["message"]["conversation_id"], item["message"]["message_id"]) for item in page["items"])
        if page["next_cursor"] is None:
            break
        page = ply.run("archive", "list", "--limit", "50", "--cursor", page["next_cursor"])[0]
    assert count == archived and len(keys) == archived, (count, len(keys), archived)
    lines.append("archive list: %d messages, each once" % count)
    return lines, max(starts) > START_LIMIT_MS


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

    ply = Ply(binary, workspace, env, OWNER)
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

    times, limits = {}, {}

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
    measure("name set", lambda i: (["name", "set", "--conversation", conversation(i + 1), "--name", "agent-%d" % i], None), effect("changed"))
    order = [conversation(i + 1) for i in range(CALLS)]
    measure("follow set", lambda i: (["follow", "set", *[a for c in (order[i:] + order[:i]) for a in ("--conversation", c)]], None), effect("changed", "unchanged"))
    measure("follow remove", lambda i: (["follow", "remove", "--conversation", conversation(i + 1)], None), effect("changed"))

    lines, failed = archive(binary, workspace, env, seed, inbox, times, limits)

    print("%-30s %6s %8s %8s %8s %8s" % ("operation", "calls", "p50 ms", "p99 ms", "max ms", "limit"))
    for name, values in times.items():
        limit = limits.get(name, CHANGES_LIMIT_MS if name.startswith("changes") else WRITE_LIMIT_MS)
        p99 = percentile(values, 99)
        over = p99 > limit
        failed = failed or over
        print("%-30s %6d %8.1f %8.1f %8.1f %8.0f%s" % (name, len(values), percentile(values, 50), p99, max(values), limit, "  OVER" if over else ""))
    for line in lines:
        print(line)
    load = os.getloadavg()
    print("load average %.2f %.2f %.2f on %d cores" % (load[0], load[1], load[2], os.cpu_count()))
    if failed:
        sys.exit("FAIL: p99 or the reader's start over the limit")
    print("PASS")


if __name__ == "__main__":
    main()
