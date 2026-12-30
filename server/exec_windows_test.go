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
	for _, want := range []string{"Write-Output '" + tok + "'", "Write-Output '中文测试 OK'", "EXIT=$__yufuCode", "$OutputEncoding"} {
		if !strings.Contains(body, want) {
			t.Fatalf("驱动脚本缺少 %q，实际:\n%s", want, body)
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
