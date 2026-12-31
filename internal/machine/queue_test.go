//go:build !windows

package machine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/plybuild/ply-testkit/wait"
)

var queueTime = time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC)

func TestCompletedJobsKeepNewestRecordsAcrossConcurrentFinishes(t *testing.T) {
	dir := t.TempDir()
	if empty, err := ReadCompletedJobs(filepath.Join(dir, "missing")); err != nil || empty.Jobs == nil || len(empty.Jobs) != 0 {
		t.Fatalf("missing queue: %+v, %v", empty, err)
	}
	jobs := make([]CompletedJob, CompletedJobLimit)
	for i := range jobs {
		jobs[i] = CompletedJob{EndedAt: queueTime.Add(-time.Duration(i) * time.Second)}
	}
	data, err := json.Marshal(jobs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, completedJobsFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	const concurrentFinishes = 4
	var finishes sync.WaitGroup
	for i := 1; i <= concurrentFinishes; i++ {
		finishes.Go(func() {
			job := CompletedJob{EndedAt: queueTime.Add(time.Duration(i) * time.Second)}
			if err := recordCompletedJob(dir, job); err != nil {
				t.Error(err)
			}
		})
	}
	finishes.Wait()

	got, err := ReadCompletedJobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Jobs) != CompletedJobLimit {
		t.Fatalf("%d completed jobs, want %d", len(got.Jobs), CompletedJobLimit)
	}
	for i, job := range got.Jobs {
		if want := queueTime.Add(time.Duration(concurrentFinishes-i) * time.Second); !job.EndedAt.Equal(want) {
			t.Fatalf("job %d ended at %v, want %v", i, job.EndedAt, want)
		}
	}
}

func joinQueue(t *testing.T, dir, kind string) *QueuePlace {
	t.Helper()
	place, _, err := JoinQueue(dir, JobRequest{Kind: kind, PID: 1}, queueTime)
	if err != nil {
		t.Fatalf("join %s: %v", kind, err)
	}
	t.Cleanup(func() { _ = place.Leave() })
	return place
}

func tryStart(t *testing.T, place *QueuePlace) bool {
	t.Helper()
	started, err := place.TryStart(queueTime)
	if err != nil {
		t.Fatal(err)
	}
	return started
}

func leaveQueue(t *testing.T, place *QueuePlace) {
	t.Helper()
	if err := place.Leave(); err != nil {
		t.Fatal(err)
	}
}

func readQueue(t *testing.T, dir string) Queue {
	t.Helper()
	q, err := ReadQueue(dir, queueTime)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// queueKinds is the kinds of the running and the waiting jobs, in queue order.
func queueKinds(q Queue) string {
	kinds := func(jobs []QueueJob) string {
		list := make([]string, len(jobs))
		for i, j := range jobs {
			list[i] = j.Kind
		}
		return strings.Join(list, ",")
	}
	return "running " + kinds(q.Running) + "; waiting " + kinds(q.Waiting)
}

func jobFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, f := range files {
		if f.Name() != queueLock && f.Name() != completedJobsFile {
			names = append(names, f.Name())
		}
	}
	return names
}

func TestQueueStartsTwoJobsOfDifferentKindsAndPassesAJobBlockedByItsKind(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	first := joinQueue(t, dir, "playwright")
	if !first.Started() {
		t.Fatal("the first job did not start in an empty queue")
	}
	second := joinQueue(t, dir, "playwright")
	if second.Started() {
		t.Fatal("two jobs of the same kind run at once")
	}
	third := joinQueue(t, dir, "go-test")
	if !third.Started() {
		t.Fatal("a job of another kind waited behind a job blocked by its own kind")
	}
	fourth := joinQueue(t, dir, "plycq")
	if fourth.Started() {
		t.Fatal("three jobs run at once")
	}
	if got, want := queueKinds(readQueue(t, dir)), "running playwright,go-test; waiting playwright,plycq"; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
	if tryStart(t, second) || tryStart(t, fourth) {
		t.Fatal("a waiting job started while both places were held")
	}

	leaveQueue(t, first)
	if tryStart(t, fourth) {
		t.Fatal("a job started ahead of an earlier job that could start")
	}
	if !tryStart(t, second) {
		t.Fatal("the earliest waiting job did not start when its kind and a place were free")
	}
	if tryStart(t, fourth) {
		t.Fatal("three jobs run at once")
	}
	leaveQueue(t, third)
	if !tryStart(t, fourth) {
		t.Fatal("the last waiting job did not start when a place was free")
	}
	if got, want := queueKinds(readQueue(t, dir)), "running playwright,plycq; waiting "; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
}

func TestQueueReservesThirdPlaceForShortJobs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	join := func(kind string, estimate time.Duration) *QueuePlace {
		t.Helper()
		place, _, err := JoinQueue(dir, JobRequest{Kind: kind, PID: 1, Estimate: estimate}, queueTime)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = place.Leave() })
		return place
	}

	first := join("playwright", 20*time.Minute)
	second := join("go-test", 20*time.Minute)
	long := join("lint", 5*time.Minute+time.Millisecond)
	sameKind := join("playwright", time.Minute)
	short := join("screenshots", 5*time.Minute)
	nextShort := join("vite", time.Minute)
	if !first.Started() || !second.Started() || !short.Started() {
		t.Fatalf("want two long jobs and the short job running, got %s", queueKinds(readQueue(t, dir)))
	}
	if long.Started() || sameKind.Started() || nextShort.Started() {
		t.Fatalf("the queue admitted an ineligible job, got %s", queueKinds(readQueue(t, dir)))
	}
	leaveQueue(t, first)
	if !tryStart(t, long) || tryStart(t, sameKind) {
		t.Fatalf("want the earlier long job to fill the regular place, got %s", queueKinds(readQueue(t, dir)))
	}
	leaveQueue(t, short)
	if tryStart(t, nextShort) || !tryStart(t, sameKind) {
		t.Fatalf("want the earlier eligible job to fill the short place, got %s", queueKinds(readQueue(t, dir)))
	}
}

func TestQueueKeepsWaitingJobsOfTheSameKindInOrder(t *testing.T) {
	short, long := int64(120), int64(1200)
	entries := []queueEntry{
		{seq: 1, job: &jobFile{State: jobRunning, Kind: "playwright"}},
		{seq: 2, job: &jobFile{State: jobRunning, Kind: "plycq"}},
		{seq: 3, job: &jobFile{State: jobWaiting, Kind: "go-test", EstimateSeconds: &long}},
		{seq: 5, job: &jobFile{State: jobWaiting, Kind: "go-test", EstimateSeconds: &short}},
	}
	if seq, shortSlot := nextJob(entries); seq != 0 {
		t.Fatalf("job %d would start (short slot %v) ahead of the earlier go-test job", seq, shortSlot)
	}
	if seq, shortSlot := nextJob(entries[1:]); seq != 3 || shortSlot {
		t.Fatalf("next job = %d (short slot %v), want job 3 in the free regular place", seq, shortSlot)
	}
}

func TestQueueUnreadableJobUsesOnePlace(t *testing.T) {
	short := int64(120)
	entries := []queueEntry{
		{seq: 1},
		{seq: 2, job: &jobFile{State: jobRunning, Kind: "playwright"}},
		{seq: 3, job: &jobFile{State: jobWaiting, Kind: "vite", EstimateSeconds: &short}},
	}
	if seq, shortSlot := nextJob(entries); seq != 3 || !shortSlot {
		t.Fatalf("next job = %d (short slot %v), want job 3 in the free short slot", seq, shortSlot)
	}
	entries[2].job.State = jobRunning
	entries = append(entries, queueEntry{seq: 4, job: &jobFile{State: jobWaiting, Kind: "lint", EstimateSeconds: &short}})
	if seq, shortSlot := nextJob(entries); seq != 0 {
		t.Fatalf("job %d would start (short slot %v) with all places occupied", seq, shortSlot)
	}
}

func joinRepoQueue(t *testing.T, dir, kind, repo string) *QueuePlace {
	t.Helper()
	place, _, err := JoinQueue(dir, JobRequest{Kind: kind, Repo: repo, PID: 1}, queueTime)
	if err != nil {
		t.Fatalf("join %s for %s: %v", kind, repo, err)
	}
	t.Cleanup(func() { _ = place.Leave() })
	return place
}

func TestQueueRunsOneJobPerRepoAndJobsOfOtherReposBeside(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	first := joinRepoQueue(t, dir, "delivery", "/w/ply/main")
	second := joinRepoQueue(t, dir, "delivery", "/w/ply/main")
	other := joinRepoQueue(t, dir, "delivery", "/w/plyapp/main")
	if !first.Started() || second.Started() || !other.Started() {
		t.Fatalf("started %v %v %v, want the first of a repo and the job of another repo", first.Started(), second.Started(), other.Started())
	}
	third := joinRepoQueue(t, dir, "delivery", "/w/ply/main")
	leaveQueue(t, other)
	if tryStart(t, second) || tryStart(t, third) {
		t.Fatal("two jobs of one repo run at once")
	}
	leaveQueue(t, first)
	if tryStart(t, third) || !tryStart(t, second) {
		t.Fatal("the jobs of a repo did not start in queue order")
	}
	repo := "/w/ply/main"
	if q := readQueue(t, dir); len(q.Running) != 1 || !reflect.DeepEqual(q.Running[0].Repo, &repo) || len(q.Waiting) != 1 || !reflect.DeepEqual(q.Waiting[0].Repo, &repo) {
		t.Fatalf("queue %+v", q)
	}
}

func TestQueueJobWithARepoWaitsOnlyForItsRepoNotItsKind(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	plain := joinQueue(t, dir, "delivery")
	withRepo := joinRepoQueue(t, dir, "delivery", "/w/ply/main")
	if !plain.Started() || !withRepo.Started() {
		t.Fatalf("started %v %v, want both", plain.Started(), withRepo.Started())
	}
}

func TestQueueReportsJobsWithAgentEstimateAndWait(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	running, _, err := JoinQueue(dir, JobRequest{Kind: "playwright", Agent: "plyapp-dev", PID: 41, Estimate: 20 * time.Minute}, queueTime)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Leave()
	waiting, joined, err := JoinQueue(dir, JobRequest{Kind: "playwright", PID: 42}, queueTime.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer waiting.Leave()
	agent, estimate, startedAt := "plyapp-dev", int64(1200), "2026-12-25T21:00:00Z"
	want := Queue{Kind: QueueKind, SchemaVersion: 1, ObservedAt: "2026-12-25T21:00:10Z", MaxRunning: 3,
		Running:    []QueueJob{{Kind: "playwright", Agent: &agent, PID: 41, EstimateSeconds: &estimate, QueuedAt: startedAt, StartedAt: &startedAt}},
		Waiting:    []QueueJob{{Kind: "playwright", PID: 42, QueuedAt: "2026-12-25T21:00:10Z"}},
		Unreadable: []string{}}
	if !reflect.DeepEqual(joined, want) {
		t.Fatalf("queue at join\n%+v\nwant\n%+v", joined, want)
	}
	later, err := ReadQueue(dir, queueTime.Add(55*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	want.ObservedAt, want.Waiting[0].WaitedSeconds = "2026-12-25T21:00:55Z", 45
	if !reflect.DeepEqual(later, want) {
		t.Fatalf("queue later\n%+v\nwant\n%+v", later, want)
	}
	wantText := "Heavy jobs: 1 of 3 running, 1 waiting\n" +
		"  running  playwright  agent plyapp-dev  pid 41  estimate 20m0s  since 2026-12-25T21:00:00Z  waited 0s\n" +
		"  waiting  playwright  pid 42  since 2026-12-25T21:00:10Z  waited 45s"
	if got := later.Text(); got != wantText {
		t.Fatalf("text\n%s\nwant\n%s", got, wantText)
	}

	if started, err := waiting.TryStart(queueTime.Add(70 * time.Second)); err != nil || started {
		t.Fatalf("started %v, %v", started, err)
	}
	leaveQueue(t, running)
	if started, err := waiting.TryStart(queueTime.Add(70 * time.Second)); err != nil || !started {
		t.Fatalf("started %v, %v", started, err)
	}
	started := readQueue(t, dir).Running
	if len(started) != 1 || started[0].StartedAt == nil || *started[0].StartedAt != "2026-12-25T21:01:10Z" || started[0].WaitedSeconds != 60 {
		t.Fatalf("started job %+v", started)
	}
}

func TestQueueLiveUnreadableJobFileHoldsAPlaceAndTheRestIsShown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "000001.json")
	if err := os.WriteFile(unreadable, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := filelock.Acquire(unreadable, filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	first := joinQueue(t, dir, "playwright")
	second := joinQueue(t, dir, "go-test")
	if !first.Started() || second.Started() {
		t.Fatalf("started %v and %v, want one place beside the unreadable job", first.Started(), second.Started())
	}
	q := readQueue(t, dir)
	if got := queueKinds(q); got != "running playwright; waiting go-test" || !reflect.DeepEqual(q.Unreadable, []string{"000001.json"}) {
		t.Fatalf("queue %q, unreadable %v", got, q.Unreadable)
	}
	if got, want := q.Text(), "Heavy jobs: 2 of 3 running, 1 waiting\n"+
		"  running  playwright  pid 1  since 2026-12-25T21:00:00Z  waited 0s\n"+
		"  running  unreadable job file 000001.json\n"+
		"  waiting  go-test  pid 1  since 2026-12-25T21:00:00Z  waited 0s"; got != want {
		t.Fatalf("text\n%s\nwant\n%s", got, want)
	}

	if err := owner.Release(); err != nil {
		t.Fatal(err)
	}
	if !tryStart(t, second) {
		t.Fatal("the place of a dead owner was not freed")
	}
	if got, want := jobFiles(t, dir), []string{"000002.json", "000003.json"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("job files %v, want %v", got, want)
	}
}

func TestQueueReadOfAMissingDirectoryCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	q := readQueue(t, dir)
	if got, want := q.Text(), "Heavy jobs: 0 of 3 running, 0 waiting"; got != want {
		t.Fatalf("text %q, want %q", got, want)
	}
	if q.Running == nil || q.Waiting == nil || q.Unreadable == nil {
		t.Fatalf("null lists in %+v", q)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("reading created the queue directory")
	}
}

func TestQueueRejectsAnInvalidKindWithoutCreatingTheQueue(t *testing.T) {
	for _, kind := range []string{"", "Playwright", "go_test", "-go", "go test", strings.Repeat("a", 33)} {
		dir := filepath.Join(t.TempDir(), "queue")
		if _, _, err := JoinQueue(dir, JobRequest{Kind: kind, PID: 1}, queueTime); err == nil || !strings.HasPrefix(err.Error(), "invalid_arguments: --kind ") {
			t.Fatalf("kind %q: %v", kind, err)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Fatalf("kind %q created the queue directory", kind)
		}
	}
}

// The tests below start ply machine run as processes: this test binary as
// TestQueueHelper, which runs the queue with a short poll and another helper
// as its command. They follow each process through its pipes, never by time.

const queueHelperVariable = "PLYTEST_QUEUE_HELPER"

func helperCommand(role ...string) []string {
	return append([]string{os.Args[0], "-test.run=^TestQueueHelper$", "--"}, role...)
}

func TestQueueHelper(t *testing.T) {
	if os.Getenv(queueHelperVariable) == "" {
		return
	}
	os.Exit(queueHelper(flag.Args()))
}

func queueHelper(args []string) int {
	switch args[0] {
	case "run": // run <dir> <kind> <agent> <command>...: ply machine run
		code, err := RunQueued(QueuedRun{Name: "ply machine run", Dir: args[1], Job: JobRequest{Kind: args[2], Agent: args[3], PID: os.Getpid()}, Command: args[4:],
			Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Notice: os.Stderr, Now: time.Now, Poll: 5 * time.Millisecond})
		if err != nil {
			fmt.Fprintln(os.Stderr, "run failed:", err)
			return 99
		}
		return code
	case "timed": // timed <dir> <command>...: ply machine run --timeout 15m, whose time runs out on SIGUSR1 and whose grace after SIGTERM runs out on SIGUSR2
		expired := map[syscall.Signal]chan time.Time{syscall.SIGUSR1: make(chan time.Time), syscall.SIGUSR2: make(chan time.Time)}
		expire := make(chan os.Signal, 2)
		signal.Notify(expire, syscall.SIGUSR1, syscall.SIGUSR2)
		go func() {
			for s := range expire {
				close(expired[s.(syscall.Signal)])
			}
		}()
		timers := []chan time.Time{expired[syscall.SIGUSR1], expired[syscall.SIGUSR2]}
		after := func(time.Duration) <-chan time.Time {
			if len(timers) == 0 {
				fmt.Fprintln(os.Stderr, "a third timer")
				os.Exit(95)
			}
			next := timers[0]
			timers = timers[1:]
			return next
		}
		code, err := RunQueued(QueuedRun{Name: "ply machine run", Dir: args[1], Job: JobRequest{Kind: "go-test", PID: os.Getpid()}, Command: args[2:],
			Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Notice: os.Stderr, Now: time.Now, Poll: 5 * time.Millisecond,
			Timeout: 15 * time.Minute, After: after, KillAfter: TimeoutKillAfter})
		if err != nil {
			fmt.Fprintln(os.Stderr, "run failed:", err)
			return 99
		}
		return code
	case "spawn": // spawn <parent> <child> <direct|orphan|own-group>: start a child, as go test starts a test binary, and wait; ignore makes the parent ignore SIGTERM; orphan starts the child through a process that ends before spawn says started; own-group starts it in a process group of its own and says its group first
		if args[1] == "ignore" {
			signal.Ignore(syscall.SIGTERM)
		}
		if args[3] == "orphan" {
			middle := exec.Command(os.Args[0], helperCommand("middle", args[2])[1:]...)
			middle.Stdout, middle.Stderr = os.Stdout, os.Stderr
			if err := middle.Run(); err != nil {
				return 96
			}
		} else if code := startChild(args[2], args[3] == "own-group"); code != 0 {
			return code
		}
		fmt.Println("started in group", syscall.Getpgrp())
		time.Sleep(2 * time.Minute)
		return 0
	case "middle": // middle <child>: start the child and end when it has set up its signals, as sh -c 'child & exit 0'
		return startChild(args[1], false)
	case "child": // child <ignore|trap|default|stay>: the child of spawn; it holds stdout until it ends
		switch args[1] {
		case "ignore":
			signal.Ignore(syscall.SIGTERM)
		case "trap":
			terminated := make(chan os.Signal, 1)
			signal.Notify(terminated, syscall.SIGTERM)
			go func() {
				<-terminated
				fmt.Println("child got terminated")
				os.Exit(6)
			}()
		case "stay": // name each SIGTERM and SIGHUP and go on
			signals := make(chan os.Signal, 2)
			signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP)
			go func() {
				for s := range signals {
					fmt.Println("child got", s)
				}
			}()
		}
		_ = os.NewFile(3, "ready").Close()
		time.Sleep(2 * time.Minute)
		fmt.Println("child ended by itself") // a test that waits for the end of stdout sees it
		return 0
	case "hold": // hold <file>: fail when another command holds the file, else run until stdin ends
		lock, err := filelock.Acquire(args[1], filelock.Options{Nonblocking: true})
		if err != nil {
			fmt.Fprintln(os.Stderr, "collision:", err)
			return 3
		}
		fmt.Println("started")
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = lock.Release()
		return 0
	case "exit": // exit <code>
		code, _ := strconv.Atoi(args[1])
		return code
	case "trap": // name the first signal and exit 5
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		go func() { // a test that gave up closes stdin
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(4)
		}()
		fmt.Println("started")
		fmt.Println("got", <-signals)
		return 5
	case "count": // count <signal number>: count that signal until SIGTERM, then tell the count and exit 23
		number, _ := strconv.Atoi(args[1])
		signals := make(chan os.Signal, 8)
		signal.Notify(signals, syscall.Signal(number), syscall.SIGTERM)
		go func() { // a test that gave up closes stdin
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(4)
		}()
		fmt.Println("started")
		for count := 0; ; {
			if <-signals == syscall.SIGTERM {
				fmt.Println("counted", count)
				return 23
			}
			count++
			fmt.Println("signal", count)
		}
	}
	return 98
}

// startChild starts the child helper with mode and returns when it has set up
// its signals.
func startChild(mode string, ownGroup bool) int {
	ready, readyW, err := os.Pipe()
	if err != nil {
		return 97
	}
	child := exec.Command(os.Args[0], helperCommand("child", mode)[1:]...)
	child.Stdout, child.Stderr, child.ExtraFiles = os.Stdout, os.Stderr, []*os.File{readyW}
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: ownGroup}
	if err := child.Start(); err != nil {
		return 96
	}
	_ = readyW.Close()
	_, _ = io.Copy(io.Discard, ready)
	if ownGroup {
		fmt.Println("child in group", child.Process.Pid)
	}
	return 0
}

type queuedRun struct {
	t              *testing.T
	command        *exec.Cmd
	stdin          *os.File
	stdout, stderr *bufio.Reader
	state          *os.ProcessState
}

// startRun starts ply machine run for one job, as the leader of a new process
// group, as a shell starts a foreground job. A test that hangs is ended after a
// minute: the runs are killed and their commands' stdin closed, so every read
// below returns.
func startRun(t *testing.T, dir, kind, agent string, command []string) *queuedRun {
	t.Helper()
	return startHelper(t, append([]string{"run", dir, kind, agent}, command...))
}

// startTimedRun starts ply machine run --timeout 15m, which runs out when the
// run gets SIGUSR1, and whose grace after SIGTERM runs out on SIGUSR2.
func startTimedRun(t *testing.T, dir string, command []string) *queuedRun {
	t.Helper()
	return startHelper(t, append([]string{"timed", dir}, command...))
}

// startHelper starts the run in a group of its own, which the cleanup kills
// with every process left in it.
func startHelper(t *testing.T, args []string) *queuedRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	c := exec.CommandContext(ctx, os.Args[0], helperCommand(args...)[1:]...)
	c.Env = append(os.Environ(), queueHelperVariable+"=1")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pipes := [3][2]*os.File{}
	for i := range pipes {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		pipes[i] = [2]*os.File{r, w}
	}
	c.Stdin, c.Stdout, c.Stderr = pipes[0][0], pipes[1][1], pipes[2][1]
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*os.File{pipes[0][0], pipes[1][1], pipes[2][1]} {
		_ = f.Close()
	}
	run := &queuedRun{t: t, command: c, stdin: pipes[0][1], stdout: bufio.NewReader(pipes[1][0]), stderr: bufio.NewReader(pipes[2][0])}
	stop := context.AfterFunc(ctx, func() { _ = run.stdin.Close() })
	t.Cleanup(func() {
		cancel()
		stop()
		_ = run.stdin.Close()
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		run.wait()
		_ = pipes[1][0].Close()
		_ = pipes[2][0].Close()
	})
	return run
}

func (r *queuedRun) wait() *os.ProcessState {
	if r.state == nil {
		_ = r.command.Wait()
		r.state = r.command.ProcessState
	}
	return r.state
}

func (r *queuedRun) line(from *bufio.Reader, stream string) string {
	r.t.Helper()
	line, err := from.ReadString('\n')
	if err != nil {
		r.t.Fatalf("%s ended after %q: %v", stream, line, err)
	}
	return strings.TrimSuffix(line, "\n")
}

// notice reads the next line ply machine run wrote on stderr.
func (r *queuedRun) notice(wantPrefix string) string {
	r.t.Helper()
	line := r.line(r.stderr, "stderr")
	// A run that waits for the queue lock longer than the notice threshold,
	// as under machine load, says so first.
	for strings.HasPrefix(line, "ply: waiting for the lock ") {
		line = r.line(r.stderr, "stderr")
	}
	if !strings.HasPrefix(line, wantPrefix) {
		r.t.Fatalf("stderr %q, want it to begin %q", line, wantPrefix)
	}
	return line
}

// output reads the next line the command wrote on stdout.
func (r *queuedRun) output(want string) {
	r.t.Helper()
	if line := r.line(r.stdout, "stdout"); line != want {
		r.t.Fatalf("stdout %q, want %q", line, want)
	}
}

// outputEnds waits until the command, the last holder of stdout, has ended.
func (r *queuedRun) outputEnds() {
	r.t.Helper()
	if rest, err := io.ReadAll(r.stdout); err != nil || len(rest) != 0 {
		r.t.Fatalf("stdout %q, %v, want it to end", rest, err)
	}
}

// childGroup reads the line of a spawn own-group command that names the group
// of its child and has the cleanup kill that group.
func (r *queuedRun) childGroup() {
	r.t.Helper()
	line := r.line(r.stdout, "stdout")
	group, err := strconv.Atoi(strings.TrimPrefix(line, "child in group "))
	if err != nil {
		r.t.Fatalf("stdout %q, want child in group <pgid>", line)
	}
	r.t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
}

// started reads the line of a spawn command that it runs, checks that the
// command has a process group of its own and has the cleanup kill that group.
func (r *queuedRun) started() {
	r.t.Helper()
	line := r.line(r.stdout, "stdout")
	group, err := strconv.Atoi(strings.TrimPrefix(line, "started in group "))
	if err != nil {
		r.t.Fatalf("stdout %q, want started in group <pgid>", line)
	}
	r.t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
	if group == r.command.Process.Pid {
		r.t.Fatalf("the command is in the group %d of its run", group)
	}
}

// release ends a hold command and returns the exit code of its run.
func (r *queuedRun) release() int {
	r.t.Helper()
	if err := r.stdin.Close(); err != nil {
		r.t.Fatal(err)
	}
	return r.wait().ExitCode()
}

func (r *queuedRun) signal(s syscall.Signal) {
	r.t.Helper()
	if err := r.command.Process.Signal(s); err != nil {
		r.t.Fatal(err)
	}
}

const (
	noticeWaiting  = "ply machine run: waiting for a place: "
	noticeStarting = "ply machine run: starting after waiting "
)

// startHolding starts a job whose command holds file, and waits until the command runs.
func startHolding(t *testing.T, dir, kind, file string) *queuedRun {
	t.Helper()
	run := startRun(t, dir, kind, "", helperCommand("hold", file))
	run.notice(noticeStarting)
	run.output("started")
	return run
}

func TestQueuedRunsOfOneKindNeverRunAtOnce(t *testing.T) {
	dir, file := filepath.Join(t.TempDir(), "queue"), filepath.Join(t.TempDir(), "held")
	first := startHolding(t, dir, "playwright", file)
	second := startRun(t, dir, "playwright", "", helperCommand("hold", file))
	second.notice(noticeWaiting)
	third := startRun(t, dir, "playwright", "", helperCommand("hold", file))
	third.notice(noticeWaiting)

	if code := first.release(); code != 0 {
		t.Fatalf("first exit %d", code)
	}
	second.notice(noticeStarting)
	second.output("started")
	if got, want := queueKinds(readQueue(t, dir)), "running playwright; waiting playwright"; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
	if code := second.release(); code != 0 {
		t.Fatalf("second exit %d", code)
	}
	third.notice(noticeStarting)
	third.output("started")
	if code := third.release(); code != 0 {
		t.Fatalf("third exit %d", code)
	}
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Fatalf("job files left: %v", files)
	}
}

func TestThirdQueuedRunWaitsWhileTwoRun(t *testing.T) {
	dir, tmp := filepath.Join(t.TempDir(), "queue"), t.TempDir()
	first := startRun(t, dir, "playwright", "plyapp-dev", helperCommand("hold", filepath.Join(tmp, "a")))
	first.notice(noticeStarting)
	first.output("started")
	second := startHolding(t, dir, "go-test", filepath.Join(tmp, "b"))
	third := startRun(t, dir, "plycq", "", helperCommand("hold", filepath.Join(tmp, "c")))
	want := fmt.Sprintf("%splaywright (agent plyapp-dev, pid %d) and go-test (pid %d) are running", noticeWaiting, first.command.Process.Pid, second.command.Process.Pid)
	if got := third.notice(noticeWaiting); got != want {
		t.Fatalf("notice %q, want %q", got, want)
	}
	if got, want := queueKinds(readQueue(t, dir)), "running playwright,go-test; waiting plycq"; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}

	if code := second.release(); code != 0 {
		t.Fatalf("second exit %d", code)
	}
	third.notice(noticeStarting)
	third.output("started")
	if got, want := queueKinds(readQueue(t, dir)), "running playwright,plycq; waiting "; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
}

func TestKilledRunningJobFreesItsPlace(t *testing.T) {
	dir, file := filepath.Join(t.TempDir(), "queue"), filepath.Join(t.TempDir(), "held")
	killed := startHolding(t, dir, "playwright", file)
	killed.signal(syscall.SIGKILL)
	killed.wait()
	// The place is free although the command outlives its killed run.
	if got, want := queueKinds(readQueue(t, dir)), "running ; waiting "; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
	// End the command so the next one can hold the file.
	killed.release()
	killed.outputEnds()

	next := startRun(t, dir, "playwright", "", helperCommand("hold", file))
	next.notice(noticeStarting)
	next.output("started")
	if got, want := jobFiles(t, dir), []string{"000001.json"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("job files %v, want %v", got, want)
	}
}

func TestKilledWaitingJobDoesNotBlockTheJobsBehindIt(t *testing.T) {
	dir, file := filepath.Join(t.TempDir(), "queue"), filepath.Join(t.TempDir(), "held")
	first := startHolding(t, dir, "playwright", file)
	killed := startRun(t, dir, "playwright", "", helperCommand("hold", file))
	killed.notice(noticeWaiting)
	last := startRun(t, dir, "playwright", "", helperCommand("hold", file))
	last.notice(noticeWaiting)

	killed.signal(syscall.SIGKILL)
	killed.wait()
	if code := first.release(); code != 0 {
		t.Fatalf("first exit %d", code)
	}
	last.notice(noticeStarting)
	last.output("started")
	if got, want := jobFiles(t, dir), []string{"000003.json"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("job files %v, want %v", got, want)
	}
}

func TestSignalToAWaitingRunRemovesItsEntry(t *testing.T) {
	dir, file := filepath.Join(t.TempDir(), "queue"), filepath.Join(t.TempDir(), "held")
	startHolding(t, dir, "playwright", file)
	waiting := startRun(t, dir, "playwright", "", helperCommand("hold", file))
	waiting.notice(noticeWaiting)

	waiting.signal(syscall.SIGTERM)
	if state := waiting.wait(); state.Success() {
		t.Fatalf("the signalled run ended with %v", state)
	}
	if got, want := queueKinds(readQueue(t, dir)), "running playwright; waiting "; got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
	if got, want := jobFiles(t, dir), []string{"000001.json"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("job files %v, want %v", got, want)
	}
}

func TestQueuedRunEndsWithTheExitCodeOfItsCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	run := startRun(t, dir, "go-test", "", helperCommand("exit", "7"))
	run.notice(noticeStarting)
	if code := run.wait().ExitCode(); code != 7 {
		t.Fatalf("exit %d, want 7", code)
	}
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Fatalf("job files left: %v", files)
	}
}

func TestQueuedRunReportsAnUnreadableCompletionFileAndKeepsTheCommandExitCode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, completedJobsFile)
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := startRun(t, dir, "go-test", "", helperCommand("exit", "7"))
	run.notice(noticeStarting)
	run.notice("ply machine run: the completed job could not be recorded:")
	if code := run.wait().ExitCode(); code != 7 {
		t.Fatalf("exit %d, want 7", code)
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "broken" {
		t.Fatalf("previous completion file: %q, %v", content, err)
	}
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Fatalf("job files left: %v", files)
	}
}

func TestQueuedRunPassesTerminateAndHangupToItsCommand(t *testing.T) {
	for _, s := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(s.String(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "queue")
			run := startRun(t, dir, "go-test", "", helperCommand("trap"))
			run.notice(noticeStarting)
			run.output("started")
			run.signal(s)
			run.output("got " + s.String())
			if code := run.wait().ExitCode(); code != 5 {
				t.Fatalf("exit %d, want the 5 of the command", code)
			}
			if files := jobFiles(t, dir); len(files) != 0 {
				t.Fatalf("job files left: %v", files)
			}
		})
	}
}

// The command has a process group of its own, so Ctrl-C and Ctrl-\ from the
// terminal reach only the run, which passes each one on once.
func TestQueuedRunPassesInterruptAndQuitToItsCommandOnce(t *testing.T) {
	for _, s := range []syscall.Signal{syscall.SIGINT, syscall.SIGQUIT} {
		t.Run(s.String(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "queue")
			run := startRun(t, dir, "go-test", "", helperCommand("count", strconv.Itoa(int(s))))
			run.notice(noticeStarting)
			run.output("started")
			// As the terminal does: one signal to the foreground group of the run.
			if err := syscall.Kill(-run.command.Process.Pid, s); err != nil {
				t.Fatal(err)
			}
			run.output("signal 1")
			run.signal(s)
			run.output("signal 2")
			// The run handles its signals in order, so the count is final when SIGTERM reaches the command.
			run.signal(syscall.SIGTERM)
			run.output("counted 2")
			if code := run.wait().ExitCode(); code != 23 {
				t.Fatalf("exit %d, want the 23 of the command", code)
			}
			if files := jobFiles(t, dir); len(files) != 0 {
				t.Fatalf("job files left: %v", files)
			}
		})
	}
}

// A signal the run passes on reaches also a descendant of the command in a
// process group of its own, once.
func TestQueuedRunPassesTerminateToAChildInItsOwnProcessGroup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	run := startRun(t, dir, "go-test", "", helperCommand("spawn", "default", "trap", "own-group"))
	run.notice(noticeStarting)
	run.childGroup()
	run.started()
	run.signal(syscall.SIGTERM)
	run.output("child got terminated")
	if code := run.wait().ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit %d, want %d", code, 128+int(syscall.SIGTERM))
	}
	run.outputEnds()
}

func TestQueuedRunWhoseCommandDiesOfASignalEndsWith128PlusTheSignal(t *testing.T) {
	dir, file := filepath.Join(t.TempDir(), "queue"), filepath.Join(t.TempDir(), "held")
	run := startHolding(t, dir, "go-test", file)
	run.signal(syscall.SIGTERM)
	if code := run.wait().ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit %d, want %d", code, 128+int(syscall.SIGTERM))
	}
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Fatalf("job files left: %v", files)
	}
}

// go test ends on SIGTERM without stopping the test binary it has started, so
// the run stops the whole process group of the command, also a process whose
// parent ended before the timeout, and kills it when it ignores SIGTERM. A
// descendant of the command in a process group of its own, as a server a test
// starts, is stopped with the group. The grace never runs out in these cases:
// the run ends because the group and that descendant are gone.
func TestQueuedRunPastItsTimeoutStopsTheProcessGroupOfItsCommandAndEndsWith124(t *testing.T) {
	for name, tc := range map[string]struct{ parent, child, start string }{
		"the group ends on SIGTERM":                     {"default", "trap", "direct"},
		"a child left without parent ends on SIGTERM":   {"default", "trap", "orphan"},
		"a child left without parent ignores SIGTERM":   {"default", "ignore", "orphan"},
		"the command and its child both ignore SIGTERM": {"ignore", "ignore", "direct"},
		"a child in its own group ends on SIGTERM":      {"default", "trap", "own-group"},
		"a child in its own group ignores SIGTERM":      {"default", "ignore", "own-group"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "queue")
			run := startTimedRun(t, dir, helperCommand("spawn", tc.parent, tc.child, tc.start))
			run.notice(noticeStarting)
			if tc.start == "own-group" {
				run.childGroup()
			}
			run.started()
			run.signal(syscall.SIGUSR1)
			run.notice("ply machine run: the command ran past --timeout 15m0s; stopping it")
			if tc.child == "trap" {
				run.output("child got terminated")
			}
			if tc.child == "ignore" || tc.parent == "ignore" {
				run.signal(syscall.SIGUSR2)
			}
			if code := run.wait().ExitCode(); code != 124 {
				t.Fatalf("exit %d, want 124", code)
			}
			run.outputEnds()
			if files := jobFiles(t, dir); len(files) != 0 {
				t.Fatalf("job files left: %v", files)
			}
		})
	}
}

// The group gets SIGTERM when the time runs out and SIGKILL only when the grace
// has run out, and signals to the run still reach the group in between.
func TestQueuedRunPastItsTimeoutKillsTheGroupOnlyAfterTheGrace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	run := startTimedRun(t, dir, helperCommand("spawn", "ignore", "stay", "orphan"))
	run.notice(noticeStarting)
	run.started()
	run.signal(syscall.SIGUSR1)
	run.notice("ply machine run: the command ran past --timeout 15m0s; stopping it")
	run.output("child got terminated")
	run.signal(syscall.SIGHUP)
	run.output("child got hangup")
	run.signal(syscall.SIGUSR2)
	if code := run.wait().ExitCode(); code != 124 {
		t.Fatalf("exit %d, want 124", code)
	}
	run.outputEnds()
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Fatalf("job files left: %v", files)
	}
}

func TestQueuedRunOfAMissingCommandFailsAndLeavesTheQueue(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	var notice strings.Builder
	_, err := RunQueued(QueuedRun{Name: "ply machine run", Dir: dir, Job: JobRequest{Kind: "go-test", PID: 1}, Command: []string{filepath.Join(dir, "missing")},
		Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, Notice: &notice, Now: func() time.Time { return queueTime }, Poll: time.Millisecond})
	if err == nil || !strings.HasPrefix(err.Error(), "command_failed: ") {
		t.Fatalf("error %v", err)
	}
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Fatalf("job files left: %v", files)
	}
	if completed, err := ReadCompletedJobs(dir); err != nil || len(completed.Jobs) != 0 {
		t.Fatalf("completed jobs: %+v, %v", completed, err)
	}
}

// A command that has ended keeps its own exit code although its timeout ran
// out before the run looked: both are ready, and the end of the command wins.
func TestAwaitCommandPrefersTheEndOfTheCommandToItsTimeout(t *testing.T) {
	expired := make(chan time.Time)
	close(expired)
	for range 100 {
		done := make(chan struct{})
		close(done)
		if awaitCommandTimeout(done, expired, nil, nil, func(os.Signal) {}) {
			t.Fatal("timed out despite the command having ended")
		}
	}
}

// A descendant outside the group is known by pid and start time: a pid the
// table shows with another start time is another process and gets no signal,
// and pid 0, 1, negative pids and Ply's own pid are never descendants.
func TestOutsideTargetsAreKnownByPidAndStartTime(t *testing.T) {
	const leader, self = 100, 50
	start := "Sun Dec 27 02:31:54 2026"
	table := strings.Join([]string{
		"    1     0     1 Fri Nov 27 21:58:23 2026    ",
		"  100    50   100 " + start,
		"  101   100   101 " + start,                 // new descendant in its own group
		"  102   100   100 " + start,                 // in the group: the group signal reaches it
		"  103   100   103 Sun Dec 27 02:40:00 2026", // pid reused: was known with another start
		"   50   100    50 " + start,                 // Ply's own pid under the leader
		"    0   100     0 " + start,
		"   -5   100    -5 " + start,
		"  bad   100   100 " + start,
	}, "\n")
	known := map[int]string{103: start, 104: start} // 104 is gone from the table
	got := outsideTargets(table, leader, self, known)
	if !reflect.DeepEqual(got, []int{101}) {
		t.Fatalf("targets %v, want [101]", got)
	}
	if want := map[int]string{101: start}; !reflect.DeepEqual(known, want) {
		t.Fatalf("known %v, want %v", known, want)
	}
	// A later table with 101 started again under the same pid sends nothing to it.
	if got := outsideTargets("  101     1   101 Sun Dec 27 03:00:00 2026\n", leader, self, known); len(got) != 0 || len(known) != 0 {
		t.Fatalf("targets %v, known %v, want none", got, known)
	}
}

func commandRun(dir string, command ...string) QueuedRun {
	return QueuedRun{Name: "ply delivery accept", Command: command, WorkDir: dir, Env: append(os.Environ(), "QUEUE_TEST_MARK=marked"),
		Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, Notice: io.Discard, KillAfter: TimeoutKillAfter}
}

func TestRunCommandRunsInItsDirectoryWithItsEnvironmentAndKeepsExit124AsTheCommandsOwn(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r := commandRun(dir, "sh", "-c", `pwd -P; echo "$QUEUE_TEST_MARK"; exit 124`)
	r.Stdout = &out
	end, err := RunCommand(r)
	if err != nil || end != (CommandEnd{Code: 124}) {
		t.Fatalf("end %+v, %v", end, err)
	}
	if want := dir + "\nmarked\n"; out.String() != want {
		t.Fatalf("stdout %q, want %q", out.String(), want)
	}
}

func TestRunCommandReportsACommandStoppedPastItsTimeout(t *testing.T) {
	expired := make(chan time.Time)
	close(expired)
	timers := []<-chan time.Time{expired, make(chan time.Time)}
	var notice strings.Builder
	r := commandRun(t.TempDir(), "sh", "-c", "sleep 600")
	r.Notice, r.Timeout = &notice, 20*time.Minute
	r.After = func(time.Duration) <-chan time.Time {
		next := timers[0]
		timers = timers[1:]
		return next
	}
	end, err := RunCommand(r)
	if err != nil || end != (CommandEnd{Code: TimeoutExitCode, TimedOut: true}) {
		t.Fatalf("end %+v, %v", end, err)
	}
	if want := "ply delivery accept: the command ran past --timeout 20m0s; stopping it\n"; notice.String() != want {
		t.Fatalf("notice %q, want %q", notice.String(), want)
	}
}

func TestRunCommandReportsASignalItPassedOn(t *testing.T) {
	read, write := io.Pipe()
	r := commandRun(t.TempDir(), "sh", "-c", "echo started; sleep 600")
	r.Stdout = write
	ended := make(chan CommandEnd, 1)
	go func() {
		end, err := RunCommand(r)
		if err != nil {
			t.Error(err)
		}
		ended <- end
	}()
	if line, err := bufio.NewReader(read).ReadString('\n'); err != nil || line != "started\n" {
		t.Fatalf("stdout %q, %v", line, err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if end := <-ended; end != (CommandEnd{Code: 128 + int(syscall.SIGHUP), Signalled: true}) {
		t.Fatalf("end %+v", end)
	}
}

func TestRunCommandThatStopsOnASignalEndsOnlyWhenItsWholeGroupIsStopped(t *testing.T) {
	dir := t.TempDir()
	r := commandRun(dir, "sh", "-c", `(trap "" HUP TERM; exec sleep 600) & echo $! > pid.tmp; mv pid.tmp pid; wait`)
	r.Stdout, r.Stderr, r.StopOnSignal = nil, nil, true
	graceOver := make(chan time.Time)
	close(graceOver)
	r.After = func(time.Duration) <-chan time.Time { return graceOver }
	ended := make(chan CommandEnd, 1)
	go func() {
		end, err := RunCommand(r)
		if err != nil {
			t.Error(err)
		}
		ended <- end
	}()
	child, err := strconv.Atoi(strings.TrimSpace(string(wait.File(t, filepath.Join(dir, "pid"), time.Minute))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if end := <-ended; !end.Signalled || end.TimedOut || end.Code != 128+int(syscall.SIGHUP) {
		t.Fatalf("end %+v", end)
	}
	wait.Until(t, "the child that ignores SIGHUP and SIGTERM is killed", 30*time.Second, func() (bool, string) {
		err := syscall.Kill(child, 0)
		return errors.Is(err, syscall.ESRCH), fmt.Sprint(err)
	})
}

func TestTheQueueBelongsToTheAccountWhateverHomeAndStateSay(t *testing.T) {
	env := map[string]string{"HOME": "/elsewhere", "XDG_STATE_HOME": "/elsewhere/state"}
	getenv := func(name string) string { return env[name] }
	account := func() (string, error) { return "/Users/someone", nil }
	if got, err := DefaultQueueDir(getenv, account); err != nil || got != "/Users/someone/.local/state/ply/machine-queue" {
		t.Fatalf("with HOME and XDG_STATE_HOME of a test: %q, %v", got, err)
	}
	env[QueueDirEnv] = "/sandbox/queue"
	if got, err := DefaultQueueDir(getenv, account); err != nil || got != "/sandbox/queue" {
		t.Fatalf("with %s: %q, %v", QueueDirEnv, got, err)
	}
	env[QueueDirEnv] = "relative/queue"
	if got, err := DefaultQueueDir(getenv, account); err == nil {
		t.Fatalf("with a relative %s: %q", QueueDirEnv, got)
	}
}

func TestAccountHomeIsNotTheHomeOfTheEnvironment(t *testing.T) {
	home, err := AccountHome()
	if err != nil || !filepath.IsAbs(home) || home == os.Getenv("HOME") {
		t.Fatalf("account home %q, %v; HOME of the isolated test is %q", home, err, os.Getenv("HOME"))
	}
}

func TestAnIsolatedTestHasAQueueOfItsOwn(t *testing.T) {
	if dir := os.Getenv(QueueDirEnv); !strings.HasPrefix(dir, os.Getenv("TMPDIR")+string(filepath.Separator)) {
		t.Fatalf("%s = %q, not inside the test's directory %s", QueueDirEnv, dir, os.Getenv("TMPDIR"))
	}
}
