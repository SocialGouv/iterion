package acp

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/SocialGouv/iterion/pkg/internal/proc"
)

// Command is an explicit host-process launch, for qualification. Env must be
// supplied (an empty slice means no environment); nil never inherits secrets.
// Production sandbox launchers can instead supply their own stream to NewClient.
type Command struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

type processStream struct {
	input  io.WriteCloser
	output io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
	wait   chan struct{}
}

func (p *processStream) Read(b []byte) (int, error)  { return p.output.Read(b) }
func (p *processStream) Write(b []byte) (int, error) { return p.input.Write(b) }
func (p *processStream) Close() error {
	p.once.Do(func() { p.cancel(); _ = p.input.Close(); _ = p.output.Close(); <-p.wait })
	return nil
}

// StartStdio owns the process and its group until stream.Close. Stderr is
// discarded: protocol errors must never implicitly publish a harness transcript.
func StartStdio(ctx context.Context, command Command) (io.ReadWriteCloser, error) {
	if !filepath.IsAbs(command.Path) || !filepath.IsAbs(command.Dir) || command.Env == nil {
		return nil, errors.New("acp: explicit absolute executable, cwd and environment required")
	}
	childCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(childCtx, command.Path, command.Args...)
	cmd.Dir = command.Dir
	cmd.Env = command.Env
	proc.TerminateGroupOnCancel(cmd)
	stderr, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		cancel()
		return nil, err
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	// Own both pipe endpoints: exec.Wait must not close stdout before the
	// protocol reader has drained the child's final acknowledgement/update.
	inputRead, stdin, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, outputWrite, err := os.Pipe()
	if err != nil {
		cancel()
		_ = inputRead.Close()
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stdin = inputRead
	cmd.Stdout = outputWrite
	err = cmd.Start()
	_ = inputRead.Close()
	_ = outputWrite.Close()
	if err != nil {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, errors.New("acp: process did not start")
	}
	p := &processStream{input: stdin, output: stdout, cancel: cancel, wait: make(chan struct{})}
	go func() { _ = cmd.Wait(); _, _ = proc.KillProcessGroup(cmd); close(p.wait) }()
	return p, nil
}
