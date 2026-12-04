//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
)

type unixPTYSession struct {
	f   *os.File
	cmd *exec.Cmd
}

func startPTYProcess(cmd *exec.Cmd, cols, rows uint16) (ptyHandle, error) {
	if cols == 0 {
		cols = 100
	}
	if rows == 0 {
		rows = 30
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, err
	}
	return &unixPTYSession{f: ptmx, cmd: cmd}, nil
}

func (s *unixPTYSession) Read(p []byte) (int, error)  { return s.f.Read(p) }
func (s *unixPTYSession) Write(p []byte) (int, error) { return s.f.Write(p) }
func (s *unixPTYSession) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	return pty.Setsize(s.f, &pty.Winsize{Cols: cols, Rows: rows})
}
func (s *unixPTYSession) Wait() error { return s.cmd.Wait() }
func (s *unixPTYSession) Close() error {
	if s.cmd != nil && s.cmd.Process != nil {
		pid := s.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		go func(p int) {
			time.Sleep(2 * time.Second)
			_ = syscall.Kill(-p, syscall.SIGKILL)
		}(pid)
	}
	return s.f.Close()
}
