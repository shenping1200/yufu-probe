//go:build windows

package main

import (
	"log"

	"golang.org/x/sys/windows/svc"
)

type winService struct {
	run func()
}

func (w *winService) Execute(args []string, req <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}
	done := make(chan struct{})
	go func() {
		w.run()
		close(done)
	}()
	changes <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				return false, 0
			}
		case <-done:
			return false, 0
		}
	}
}

// runAsService 以 Windows 服务方式启动；直接双击/命令行运行时按普通进程启动。
func runAsService(fn func()) {
	isSvc, err := svc.IsWindowsService()
	if err == nil && isSvc {
		if err := svc.Run("YuFuProbe", &winService{run: fn}); err != nil {
			log.Printf("[agent] Windows 服务运行失败: %v", err)
		}
		return
	}
	fn()
}
