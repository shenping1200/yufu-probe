package main

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestBuildWindowsExecScript(t *testing.T) {
	tok := "YUFU_EXEC_abc123"
	script := buildWindowsExecScript("Write-Output '中文测试 OK'\nGet-Location", tok)
	if !strings.HasPrefix(script, winPSPrefix) {
		t.Fatalf("应以 Windows 标记开头，实际 %q", script[:min(40, len(script))])
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(script, winPSPrefix))
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	body := string(decoded)
	userB64 := base64.StdEncoding.EncodeToString([]byte("Write-Output '中文测试 OK'\nGet-Location"))
	for _, want := range []string{"Write-Output '" + tok + "'", "FromBase64String('" + userB64 + "')", "EXIT=$__yufuCode", "$OutputEncoding", "Start-Process"} {
		if !strings.Contains(body, want) {
			t.Fatalf("驱动脚本缺少 %q，实际:\n%s", want, body)
		}
	}
	// 驱动脚本自身必须纯 ASCII，避免 PowerShell 5.1 管道按 ANSI 解码乱码
	for _, r := range body {
		if r > 127 {
			t.Fatalf("驱动脚本含非 ASCII 字符 %q", r)
		}
	}
	// 标记与退出码解析必须与 Linux 版一致
	raw := tok + "\r\n中文测试 OK\r\nEXIT=0\r\n" + tok + "\r\n"
	res := parseExecOutput(raw, tok)
	if res.Status != "ok" || res.ExitCode != 0 || res.Stdout != "中文测试 OK" {
		t.Fatalf("解析结果异常: %+v", res)
	}
	rawFail := tok + "\r\n出错啦\r\nEXIT=3\r\n" + tok + "\r\n"
	res = parseExecOutput(rawFail, tok)
	if res.ExitCode != 3 || res.Stdout != "出错啦" {
		t.Fatalf("失败码解析异常: %+v", res)
	}
}

func TestClientIsWindows(t *testing.T) {
	var c Client
	if c.isWindows() {
		t.Fatal("未设置平台时不应判为 Windows")
	}
	c.setPlatform("windows", "windows")
	if !c.isWindows() {
		t.Fatal("platform=windows 应判为 Windows")
	}
	c.setPlatform("linux", "Ubuntu")
	if c.isWindows() {
		t.Fatal("Linux 不应判为 Windows")
	}
	c.setPlatform("", "Microsoft Windows Server 2022")
	if !c.isWindows() {
		t.Fatal("os 含 Windows 应判为 Windows")
	}
}
