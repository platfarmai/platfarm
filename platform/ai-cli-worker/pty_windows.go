//go:build windows

package main

import (
	"io"
	"os/exec"
)

type winPipeSession struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	cmd    *exec.Cmd
}

func startPTYProcess(cmd *exec.Cmd, _, _ uint16) (ptyHandle, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		_ = pw.Close()
	}()
	return &winPipeSession{stdin: stdin, stdout: pr, cmd: cmd}, nil
}

func (s *winPipeSession) Read(p []byte) (int, error)   { return s.stdout.Read(p) }
func (s *winPipeSession) Write(p []byte) (int, error)  { return s.stdin.Write(p) }
func (s *winPipeSession) Resize(_, _ uint16) error     { return nil }
func (s *winPipeSession) Wait() error                  { return nil }
func (s *winPipeSession) Close() error {
	_ = s.stdin.Close()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	return s.stdout.Close()
}
