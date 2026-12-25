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

// QueuedRun is one ply machine run: a command that waits for its place in the
// queue of Dir. Notice gets the lines about waiting and starting; Poll is how
// often a waiting run reads the queue.
type QueuedRun struct {
	Dir            string
	Job            JobRequest
	Command        []string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Notice         io.Writer
	Now            func() time.Time
	Poll           time.Duration
}

// RunQueued waits until the queue lets the job start, runs the command and
// leaves the queue. The code is the command's exit code, or 128 plus the
// signal the command died of.
//
// A run that waits handles no signal: its place goes with the process. While
// the command runs, TERM and HUP are passed on to it, and the run waits for the
// command and removes its entry. INT and QUIT are left to the terminal, which
// sends them to the whole foreground group and so to the command itself: the
// run only outlives them, since passing them on would give the command two.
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
	if err := c.Start(); err != nil {
		return 0, fmt.Errorf("command_failed: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	for {
		select {
		case s := <-signals:
			if s == syscall.SIGTERM || s == syscall.SIGHUP {
				_ = c.Process.Signal(s)
			}
		case err := <-done:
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
