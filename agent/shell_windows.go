//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// winPSPrefix 服务端 exec 下发的 Windows 脚本标记：后面跟一段 base64（UTF-8 的 PowerShell 脚本）。
// 用单条消息整块下发，避免服务端 3KB 切片把脚本拆散；纯 ASCII，绕开 PowerShell 5.1 的管道输入编码问题。
const winPSPrefix = "__YUFU_WIN_PS__"

// winPromptCmd 用 [Console]::Out 直接写提示符，保证 stdout 重定向到管道时也能显示。
// powershell.exe -Command - 从管道读 stdin 属于非交互模式，本身不会打印 PS> 提示符，
// 所以打开终端时先发横幅+提示符，每条交互命令执行完再由 PowerShell 自己补一个提示符。
const winPromptCmd = "[Console]::Out.Write(('PS ' + (Get-Location).Path + '> '))\r\n"

// startShell 在 Windows 上启动常驻 PowerShell，用标准输入输出管道替代 Unix 伪终端。
// 中文处理：写入的命令先落盘为带 UTF-8 BOM 的 .ps1 临时文件，再向 stdin 发送纯 ASCII 的
// dot-source 调用（. 'path'），这样既保留当前会话的 cd/变量，又不受 PowerShell 5.1
// 管道按系统代码页解码的影响；输出侧把 [Console]::OutputEncoding 设为 UTF-8。
func startShell(r *Reporter, session string, cols, rows int) (*shellSession, error) {
	cmd := exec.Command("powershell.exe", "-NoLogo", "-NoProfile", "-NoExit", "-Command", "-")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stdoutW
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	// 父进程必须关闭写端，子进程退出后读端才会收到 EOF
	_ = stdoutW.Close()

	var wmu sync.Mutex
	var pending []byte
	var seq int
	var lastFile string
	cleanTag := strings.Map(func(c rune) rune {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			return c
		}
		return '_'
	}, session)

	runPS := func(text string, interactive bool) {
		if strings.TrimSpace(text) == "" {
			if interactive {
				_, _ = stdin.Write([]byte(winPromptCmd))
			}
			return
		}
		seq++
		path := filepath.Join(os.TempDir(), fmt.Sprintf("yufu_ps_%s_%d.ps1", cleanTag, seq))
		body := text
		if interactive {
			body += "\r\n" + winPromptCmd
		}
		data := append([]byte{0xEF, 0xBB, 0xBF}, []byte(body)...)
		if err := os.WriteFile(path, data, 0600); err != nil {
			r.sendShellData(session, []byte("\r\n[!] 写入临时脚本失败: "+err.Error()+"\r\n"))
			return
		}
		// 纯 ASCII 指令，PowerShell 读 .ps1 时按 BOM 识别 UTF-8，中文命令与多行脚本都正常。
		line := ". '" + strings.ReplaceAll(path, "'", "''") + "'\r\n"
		if _, err := stdin.Write([]byte(line)); err != nil {
			_ = os.Remove(path)
			return
		}
		if lastFile != "" && lastFile != path {
			_ = os.Remove(lastFile)
		}
		lastFile = path
	}

	// 首行初始化只含 ASCII：统一输出为 UTF-8，进度条不刷屏，并打印首屏提示符。
	r.sendShellData(session, []byte("[YuFu Probe] Windows PowerShell Web Terminal ready\r\n"))
	_, _ = stdin.Write([]byte("[Console]::OutputEncoding=[Text.Encoding]::UTF8; $ProgressPreference='SilentlyContinue'; $ErrorActionPreference='Continue'\r\n" + winPromptCmd))

	s := &shellSession{
		write: func(raw []byte) error {
			wmu.Lock()
			defer wmu.Unlock()
			if bytes.HasPrefix(raw, []byte(winPSPrefix)) {
				// 服务端 exec 驱动脚本：整块下发，先清掉未完成的交互缓存
				pending = nil
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw[len(winPSPrefix):])))
				if err != nil {
					r.sendShellData(session, []byte("\r\n[!] 解码脚本失败: "+err.Error()+"\r\n"))
					return nil
				}
				runPS(string(decoded), false)
				return nil
			}
			// 交互终端输入：xterm.js 回车发的是 \r（不是 \n），且管道模式下
			// powershell.exe 不会回显输入，所以这里逐字节处理回车/退格/Ctrl+C 并本地回显。
			// 回显按整块发送，避免把 UTF-8 多字节中文拆成单字节帧导致前端乱码
			var echoBuf []byte
			for _, b := range raw {
				switch {
				case b == '\r' || b == '\n':
					line := string(pending)
					pending = nil
					runPS(line, true)
				case b == 0x7f || b == 0x08:
					if len(pending) > 0 {
						// 删除最后一个 UTF-8 字符（含其续字节）
						n := len(pending)
						for n > 0 && (pending[n-1]&0xC0) == 0x80 {
							n--
						}
						if n > 0 {
							n--
						}
						pending = pending[:n]
						echoBuf = append(echoBuf, []byte("\b \b")...)
					}
				case b == 0x03:
					pending = nil
					echoBuf = append(echoBuf, []byte("^C\r\n")...)
					_, _ = stdin.Write([]byte(winPromptCmd))
				case b >= 0x20 || b == '\t':
					pending = append(pending, b)
					echoBuf = append(echoBuf, b)
				}
			}
			if len(echoBuf) > 0 {
				r.sendShellData(session, echoBuf)
			}
			return nil
		},
		read:   stdoutR.Read,
		resize: nil, // 管道没有窗口尺寸概念，忽略即可
		close: func() {
			_ = stdin.Close()
			_ = stdoutR.Close()
			wmu.Lock()
			if lastFile != "" {
				_ = os.Remove(lastFile)
			}
			wmu.Unlock()
		},
		cmd: cmd,
	}
	return s, nil
}
