package issuesources

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
)

const maxSourceOutput = 4 * 1024 * 1024

type sourceProcessResult struct {
	stdout []byte
	exit   int
	err    error
}

func callSource(ctx context.Context, argv []string) (sourceDocument, *SourceError) {
	result := runSourceProcess(ctx, argv)
	if result.err != nil {
		switch {
		case errors.Is(result.err, context.DeadlineExceeded):
			return sourceDocument{}, &SourceError{Code: codeTimeout, Description: "The issue source exceeded its time limit."}
		case errors.Is(result.err, exec.ErrNotFound), errors.Is(result.err, os.ErrNotExist):
			return sourceDocument{}, &SourceError{Code: codeMissing, Description: "The issue source command was not found."}
		default:
			return sourceDocument{}, invalidSourceError()
		}
	}
	if len(result.stdout) > maxSourceOutput || (result.exit != 0 && result.exit != 1) {
		return sourceDocument{}, invalidSourceError()
	}
	doc, err := decodeSource(result.stdout)
	if err != nil || (doc.Status == statusOK) != (result.exit == 0) {
		return sourceDocument{}, invalidSourceError()
	}
	return doc, nil
}

func invalidSourceError() *SourceError {
	return &SourceError{Code: codeInvalid, Description: "The issue source did not return a valid PlyIssueSource@1 result."}
}

func runSourceProcess(ctx context.Context, argv []string) sourceProcessResult {
	if err := context.Cause(ctx); err != nil {
		return sourceProcessResult{err: err}
	}
	// Nil stdin and stderr connect to the null device. Only stdout is captured.
	command := exec.Command(argv[0], argv[1:]...)
	prepareSourceProcess(command)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return sourceProcessResult{err: err}
	}
	if err := command.Start(); err != nil {
		return sourceProcessResult{err: err}
	}
	done := make(chan sourceProcessResult, 1)
	go func() {
		data, readErr := io.ReadAll(io.LimitReader(stdout, maxSourceOutput+1))
		if len(data) > maxSourceOutput {
			killSourceProcess(command)
		}
		waitErr := command.Wait()
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			done <- sourceProcessResult{stdout: data, exit: exitErr.ExitCode(), err: readErr}
			return
		}
		done <- sourceProcessResult{stdout: data, err: errors.Join(readErr, waitErr)}
	}()

	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		killSourceProcess(command)
		_ = stdout.Close()
		<-done
		return sourceProcessResult{err: context.Cause(ctx)}
	}
}
