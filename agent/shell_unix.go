//go:build !windows

package main

import (
	"os"
	"os/exec"

	"github.com/creack/pty"
)

// startShell 在 Linux/macOS 上启动 /bin/bash -l 并分配伪终端。
func startShell(r *Reporter, session string, cols, rows int) (*shellSession, error) {
	cmd := exec.Command("/bin/bash", "-l")
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		return nil, err
	}
	return &shellSession{
		write: func(b []byte) error { _, err := f.Write(b); return err },
		read:  f.Read,
		resize: func(c, rr int) {
			_ = pty.Setsize(f, &pty.Winsize{Rows: uint16(rr), Cols: uint16(c)})
		},
		close: func() { _ = f.Close() },
		cmd:   cmd,
	}, nil
}
