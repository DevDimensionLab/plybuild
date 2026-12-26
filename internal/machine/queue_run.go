package machine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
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
// queue of Dir. Notice gets the lines about waiting, starting and stopping;
// Poll is how often a waiting run reads the queue. A Timeout above zero is
// waited for with After from the start of the command, and so is KillAfter, the
// grace after SIGTERM.
type QueuedRun struct {
	Dir            string
	Job            JobRequest
	Command        []string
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
// reaches only the run, which is in its foreground group.
//
// A command that runs past Timeout is stopped with its whole process group:
// SIGTERM to the group, and SIGKILL to the group when it is not gone after
// KillAfter. Signals are still passed on meanwhile. A process that has left
// the group is not stopped.
func RunQueued(r QueuedRun) (int, error) {
	queued := r.Now()
	place, q, err := JoinQueue(r.Dir, r.Job, queued)
	if err != nil {
		return 0, err
	}
	if !place.Started() {
		fmt.Fprintln(r.Notice, waitNotice(q))
	}
	for started := place.Started(); !started; {
		time.Sleep(r.Poll)
		if started, err = place.TryStart(r.Now()); err != nil {
			_ = place.Leave()
			return 0, err
		}
	}
	fmt.Fprintf(r.Notice, "ply machine run: starting after waiting %s\n", r.Now().Sub(queued).Round(time.Second))

	signals := make(chan os.Signal, 8)
	// Caught, not ignored: the command would inherit an ignored signal.
	signal.Notify(signals, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	code, err := runCommand(r, signals)
	if leaveErr := place.Leave(); leaveErr != nil {
		fmt.Fprintf(r.Notice, "ply machine run: the queue entry was not removed: %v\n", leaveErr)
	}
	return code, err
}

func runCommand(r QueuedRun, signals <-chan os.Signal) (int, error) {
	c := exec.Command(r.Command[0], r.Command[1:]...)
	c.Stdin, c.Stdout, c.Stderr = r.Stdin, r.Stdout, r.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return 0, fmt.Errorf("command_failed: %w", err)
	}
	// The group has the pid of the command, and cannot get another leader while a member lives.
	group := c.Process.Pid
	forward := func(s os.Signal) { _ = syscall.Kill(-group, s.(syscall.Signal)) }
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	var timeout <-chan time.Time
	if r.Timeout > 0 {
		timeout = r.After(r.Timeout)
	}
	timedOut, err := awaitCommand(done, timeout, signals, forward)
	if timedOut {
		fmt.Fprintf(r.Notice, "ply machine run: the command ran past --timeout %s; stopping it\n", r.Timeout)
		r.stop(group, done, signals, forward)
		return TimeoutExitCode, nil
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case !errors.As(err, &exit):
		return 0, fmt.Errorf("command_failed: %w", err)
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return exit.ExitCode(), nil
}

// awaitCommand passes signals on until the command ends or its timeout runs
// out. A command that has ended when the timeout runs out is not timed out.
func awaitCommand(done <-chan error, timeout <-chan time.Time, signals <-chan os.Signal, forward func(os.Signal)) (bool, error) {
	for {
		select {
		case <-timeout:
			select {
			case err := <-done:
				return false, err
			default:
				return true, nil
			}
		case s := <-signals:
			forward(s)
		case err := <-done:
			return false, err
		}
	}
}

// stop ends a command that ran past its timeout with its process group, and
// returns when the command has ended and the group is gone, or when the group
// has been killed and the command has ended.
func (r QueuedRun) stop(group int, done <-chan error, signals <-chan os.Signal, forward func(os.Signal)) {
	forward(syscall.SIGTERM)
	kill := r.After(r.KillAfter)
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for ended := false; ; {
		select {
		case <-done:
			ended, done = true, nil
		case s := <-signals:
			forward(s)
		case <-poll.C:
			// Only ESRCH tells that no process is left; macOS may answer EPERM for a group of zombies.
			if ended && errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) {
				return
			}
		case <-kill:
			forward(syscall.SIGKILL)
			if !ended {
				<-done
			}
			return
		}
	}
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
	b.WriteString("ply machine run: waiting for a place: ")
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
