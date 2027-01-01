package machine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// TimeoutKillAfter is how long a command that ran past its timeout has to end
// after SIGTERM before it is killed.
const TimeoutKillAfter = 10 * time.Second

// TimeoutExitCode is the exit code of a run whose command ran past its
// timeout, as GNU timeout has it.
const TimeoutExitCode = 124

// QueuedRun is one ply machine run: a command that waits for its place in the
// queue of Dir. Notice gets the lines about waiting, starting and stopping,
// each beginning with Name; Poll is how often a waiting run reads the queue. A
// Timeout above zero is waited for with After from the start of the command,
// and so is KillAfter, the grace after SIGTERM. The command runs in WorkDir
// with Env; empty, they are those of this process. With StopOnSignal a signal
// this process gets stops the command as its timeout does.
type QueuedRun struct {
	Name           string
	Dir            string
	Job            JobRequest
	Command        []string
	WorkDir        string
	Env            []string
	StopOnSignal   bool
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Notice         io.Writer
	Now            func() time.Time
	Poll           time.Duration
	Timeout        time.Duration
	After          func(time.Duration) <-chan time.Time
	KillAfter      time.Duration
}

// RunQueued waits until the queue lets the job start, runs the command and
// leaves the queue. The code is the command's exit code, or 128 plus the
// signal the command died of, or TimeoutExitCode when it ran past Timeout.
//
// A run that waits handles no signal: its place goes with the process. The
// command runs in a process group of its own. While it runs, INT, QUIT, TERM
// and HUP are passed on to that group, once for each the run gets; the terminal
// reaches only the run, which is in its foreground group. Each signal reaches
// also the descendants of the command in another process group, read from the
// process tree before the signal is sent, and those found before.
//
// A command that runs past Timeout is stopped with its whole process group and
// those descendants: SIGTERM to them, and SIGKILL to them when they are not
// gone after KillAfter. Signals are still passed on meanwhile. A process
// outside the group whose parent ended before the stop is no longer in the
// tree and is not stopped.
func RunQueued(r QueuedRun) (int, error) {
	place, err := AwaitPlace(r)
	if err != nil {
		return 0, err
	}
	repo, commit, clean := completedJobGit(r.Job.Cwd)
	startedAt := r.Now().UTC()
	end, err := RunCommand(r)
	if err == nil {
		job := CompletedJob{
			Kind: r.Job.Kind, Command: r.Command, Cwd: place.job.Cwd, Repo: repo, Commit: commit, Clean: clean,
			Agent: place.job.Agent, StartedAt: startedAt, EndedAt: r.Now().UTC(), ExitCode: end.Code,
		}
		if recordErr := recordCompletedJob(r.Dir, job); recordErr != nil {
			fmt.Fprintf(r.Notice, "%s: the completed job could not be recorded: %v\n", r.Name, recordErr)
		}
	}
	if leaveErr := place.Leave(); leaveErr != nil {
		fmt.Fprintf(r.Notice, "%s: the queue entry was not removed: %v\n", r.Name, leaveErr)
	}
	return end.Code, err
}

func AwaitPlace(r QueuedRun) (*QueuePlace, error) {
	queued := r.Now()
	place, q, err := JoinQueue(r.Dir, r.Job, queued)
	if err != nil {
		return nil, err
	}
	if !place.Started() {
		fmt.Fprintln(r.Notice, r.Name+": "+waitNotice(q))
	}
	for started := place.Started(); !started; {
		time.Sleep(r.Poll)
		if started, err = place.TryStart(r.Now()); err != nil {
			_ = place.Leave()
			return nil, err
		}
	}
	fmt.Fprintf(r.Notice, "%s: starting after waiting %s", r.Name, r.Now().Sub(queued).Round(time.Second))
	if place.job.ShortSlot {
		fmt.Fprintf(r.Notice, " (%s)", shortSlotLabel)
	}
	fmt.Fprintln(r.Notice)
	return place, nil
}

type CommandEnd struct {
	Code      int
	TimedOut  bool
	Signalled bool
}

func RunCommand(r QueuedRun) (CommandEnd, error) {
	signals := make(chan os.Signal, 8)
	// Caught, not ignored: the command would inherit an ignored signal.
	signal.Notify(signals, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	return runCommand(r, signals)
}

func runCommand(r QueuedRun, signals <-chan os.Signal) (CommandEnd, error) {
	c := exec.Command(r.Command[0], r.Command[1:]...)
	c.Dir, c.Env = r.WorkDir, r.Env
	c.Stdin, c.Stdout, c.Stderr = r.Stdin, r.Stdout, r.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return CommandEnd{}, fmt.Errorf("command_failed: %w", err)
	}
	// The group has the pid of the command, and cannot get another leader while a member lives.
	job := &jobProcesses{name: r.Name, group: c.Process.Pid, outside: map[int]string{}, notice: r.Notice}
	var end CommandEnd
	interrupted := make(chan struct{})
	forward := func(s os.Signal) {
		job.signal(s)
		if r.StopOnSignal && !end.Signalled {
			close(interrupted)
		}
		end.Signalled = true
	}
	var err error
	done := make(chan struct{})
	go func() {
		err = c.Wait()
		close(done)
	}()
	var timeout <-chan time.Time
	if r.Timeout > 0 {
		timeout = r.After(r.Timeout)
	}
	pastTimeout := awaitCommandTimeout(done, timeout, interrupted, signals, forward)
	switch {
	case r.StopOnSignal && end.Signalled:
		r.stop(job, done, signals, forward)
	case pastTimeout:
		fmt.Fprintf(r.Notice, "%s: the command ran past --timeout %s; stopping it\n", r.Name, r.Timeout)
		r.stop(job, done, signals, forward)
		end.Code, end.TimedOut = TimeoutExitCode, true
		return end, nil
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return end, nil
	case !errors.As(err, &exit):
		return end, fmt.Errorf("command_failed: %w", err)
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		end.Code = 128 + int(status.Signal())
		return end, nil
	}
	end.Code = exit.ExitCode()
	return end, nil
}

// awaitCommandTimeout passes signals on until the command ends or its timeout runs
// out. A command that has ended when the timeout runs out is not timed out.
func awaitCommandTimeout(done <-chan struct{}, timeout <-chan time.Time, interrupted <-chan struct{}, signals <-chan os.Signal, forward func(os.Signal)) bool {
	for {
		select {
		case <-interrupted:
			return false
		case <-timeout:
			select {
			case <-done:
				return false
			default:
				return true
			}
		case s := <-signals:
			forward(s)
		case <-done:
			return false
		}
	}
}

// stop ends a command that ran past its timeout with its process group and the
// descendants outside it, and returns when the command has ended and they are
// gone, or when they have been killed and the command has ended.
func (r QueuedRun) stop(job *jobProcesses, done <-chan struct{}, signals <-chan os.Signal, forward func(os.Signal)) {
	job.signal(syscall.SIGTERM)
	kill := r.After(r.KillAfter)
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for ended := false; ; {
		select {
		case <-done: // The command is already classified as timed out or interrupted.
			ended, done = true, nil
		case s := <-signals:
			forward(s)
		case <-poll.C:
			if ended && job.gone() {
				return
			}
		case <-kill:
			job.signal(syscall.SIGKILL)
			if !ended {
				<-done // Wait for the killed command to be reaped.
			}
			return
		}
	}
}

// jobProcesses are the processes of a command: its process group, whose
// leader is the command, and the descendants outside the group found so far,
// each with its start time as ps shows it.
type jobProcesses struct {
	name    string
	group   int
	outside map[int]string
	notice  io.Writer
}

// signal sends s to the group and to the descendants outside it. They are read
// before the group gets s, since a parent that ends on s leaves its children
// out of the tree. A descendant gets s only while the table shows its pid with
// the start time it was found with; without a table only the group gets s.
func (j *jobProcesses) signal(s os.Signal) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,lstart=").Output()
	var targets []int
	if err != nil {
		fmt.Fprintf(j.notice, "%s: the process tree was not read; only the process group of the command gets %s: %v\n", j.name, s, err)
	} else {
		targets = outsideTargets(string(out), j.group, os.Getpid(), j.outside)
	}
	_ = syscall.Kill(-j.group, s.(syscall.Signal))
	for _, pid := range targets {
		_ = syscall.Kill(pid, s.(syscall.Signal))
	}
}

// gone reports whether no process of the group and none of the descendants
// outside it is left.
func (j *jobProcesses) gone() bool {
	// Only ESRCH tells that no process is left; macOS may answer EPERM for a group of zombies.
	if !errors.Is(syscall.Kill(-j.group, 0), syscall.ESRCH) {
		return false
	}
	for pid := range j.outside {
		if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return false
		}
	}
	return true
}

// outsideTargets reads "pid ppid pgid lstart" lines, adds the descendants of
// leader in another process group to known with their start time, removes
// from known each pid the table no longer shows with the same start time, and
// returns the pids left in known, in order. Pid 0, 1, negative pids and self
// are never descendants.
func outsideTargets(ps string, leader, self int, known map[int]string) []int {
	children := map[int][]int{}
	groupOf, startOf := map[int]int{}, map[int]string{}
	for line := range strings.Lines(ps) {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		var numbers [3]int
		var err error
		for i, field := range fields[:3] {
			if numbers[i], err = strconv.Atoi(field); err != nil {
				break
			}
		}
		if pid := numbers[0]; err == nil && pid > 1 && pid != self {
			children[numbers[1]] = append(children[numbers[1]], pid)
			groupOf[pid], startOf[pid] = numbers[2], strings.Join(fields[3:], " ")
		}
	}
	for next := children[leader]; len(next) > 0; {
		pid := next[0]
		next = append(next[1:], children[pid]...)
		if _, seen := known[pid]; !seen && groupOf[pid] != leader {
			known[pid] = startOf[pid]
		}
	}
	targets := []int{}
	for pid, start := range known {
		if startOf[pid] != start {
			delete(known, pid)
			continue
		}
		targets = append(targets, pid)
	}
	slices.Sort(targets)
	return targets
}

// waitNotice says who holds the places when a job has to wait. The job itself
// is the last one waiting in q.
func waitNotice(q Queue) string {
	var holders []string
	for _, j := range q.Running {
		if j.Agent == nil {
			holders = append(holders, fmt.Sprintf("%s (pid %d)", j.Kind, j.PID))
		} else {
			holders = append(holders, fmt.Sprintf("%s (agent %s, pid %d)", j.Kind, *j.Agent, j.PID))
		}
	}
	for _, name := range q.Unreadable {
		holders = append(holders, "the unreadable job file "+name)
	}
	var b strings.Builder
	b.WriteString("waiting for a place: ")
	switch len(holders) {
	case 0:
		b.WriteString("no job is running")
	case 1:
		b.WriteString(holders[0] + " is running")
	default:
		b.WriteString(strings.Join(holders[:len(holders)-1], ", ") + " and " + holders[len(holders)-1] + " are running")
	}
	switch ahead := len(q.Waiting) - 1; {
	case ahead == 1:
		b.WriteString("; 1 job is ahead in the queue")
	case ahead > 1:
		fmt.Fprintf(&b, "; %d jobs are ahead in the queue", ahead)
	}
	return b.String()
}
