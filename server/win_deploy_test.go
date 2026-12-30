package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

func TestNormalizeDeployPlatform(t *testing.T) {
	cases := map[string]string{
		"":        "linux",
		"linux":   "linux",
		"Linux":   "linux",
		"win":     "win",
		"WIN":     "win",
		"Windows": "win",
		"win64":   "win",
		"other":   "linux",
	}
	for in, want := range cases {
		if got := normalizeDeployPlatform(in); got != want {
			t.Fatalf("normalizeDeployPlatform(%q)=%q, want %q", in, got, want)
		}
	}
}

func TestAgentPlatform(t *testing.T) {
	cases := []struct {
		a    AgentRow
		want string
	}{
		{AgentRow{OS: "Windows", Platform: "Microsoft Windows 10 Pro for Workstations"}, "win"},
		{AgentRow{OS: "Windows", Platform: ""}, "win"},
		{AgentRow{OS: "Linux", Platform: "Ubuntu"}, "linux"},
		{AgentRow{OS: "", Platform: ""}, "linux"},
	}
	for _, c := range cases {
		if got := agentPlatform(c.a); got != c.want {
			t.Fatalf("agentPlatform(%+v)=%q, want %q", c.a, got, c.want)
		}
	}
}

func TestWinXmrigInspectDecision(t *testing.T) {
	// Windows 精查命令输出协议与 Linux 一致，复用 xmrigInspectDecision
	cases := []struct {
		stdout string
		deploy bool
	}{
		{"XMRIG_NONE\r\n", true},
		{"XMRIG_CPU=0\r\n", true},
		{"XMRIG_CPU=19\r\n", true},
		{"XMRIG_CPU=20\r\n", false},
		{"XMRIG_CPU=85\r\n", false},
	}
	for _, c := range cases {
		got, _ := xmrigInspectDecision(ExecResult{Status: "ok", ExitCode: 0, Stdout: c.stdout})
		if got != c.deploy {
			t.Fatalf("stdout=%q: deploy=%v, want %v", c.stdout, got, c.deploy)
		}
	}
	// 确认 Windows 精查命令是纯 ASCII 且包含关键输出标记
	for _, cmd := range []string{deployXmrigInspectCmdWin, deployXmrigCheckCmdWin, deployDefaultCmdWin} {
		for _, b := range []byte(cmd) {
			if b > 127 {
				t.Fatalf("Windows 命令含非 ASCII 字节: %q", cmd)
			}
		}
	}
	if !strings.Contains(deployXmrigInspectCmdWin, "XMRIG_NONE") || !strings.Contains(deployXmrigInspectCmdWin, "XMRIG_CPU=") {
		t.Fatal("Windows 精查命令缺少输出标记")
	}
}

func TestWinDeploySuccessRecognition(t *testing.T) {
	good := "===== MINER: ty261230220000 =====\r\nName    Status    StartType\r\nCfRelay   Running   Automatic\r\nXmrMiner  Running   Automatic\r\n"
	if !deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: good}, "MINER:") {
		t.Fatal("Windows 正常部署应判成功")
	}
	badCases := []struct {
		name string
		out  string
	}{
		{"服务未运行", "===== MINER: ty261230220000 =====\r\nCfRelay   Stopped\r\nXmrMiner  Running\r\n"},
		{"缺少服务行", "===== MINER: ty261230220000 =====\r\n"},
		{"下载失败", "ALL_SRC_FAILED"},
		{"失败标记", "===== MINER: x =====\r\n[X] 全部源下载失败\r\nCfRelay Running\r\nXmrMiner Running\r\n"},
		{"缺少关键词", good},
	}
	for _, c := range badCases {
		kw := ""
		if c.name == "缺少关键词" {
			kw = "NOT_PRESENT"
		}
		if deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: c.out}, kw) {
			t.Fatalf("%s: 应判失败", c.name)
		}
	}
	// Linux CF 中继脚本判定不受影响
	linux := "[矿机部署] 开始时间: 2026\r\nnew job from 127.0.0.1:3333\r\n中继PID : 123\r\n守护PID : 456\r\n挖矿PID : 789\r\n"
	if !deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: linux}, "") {
		t.Fatal("Linux CF 中继脚本判定被破坏")
	}
}

func TestWinDeployPlatformDBRoundTripAndAPI(t *testing.T) {
	db := testDB(t)
	r := &DeployRule{
		Name:              "Win 自动部署",
		Platform:          "win",
		SourceGroups:      []string{"win组"},
		Command:           deployDefaultCmdWin,
		SuccessKeywords:   "MINER:",
		Enabled:           true,
		Concurrency:       1,
		Timeout:           180,
		CheckXmrig:        true,
		XmrigIdleRedeploy: true,
	}
	if err := CreateDeployRule(db, r, "pw"); err != nil {
		t.Fatalf("CreateDeployRule: %v", err)
	}
	all, err := ListDeployRules(db)
	if err != nil || len(all) != 1 {
		t.Fatalf("ListDeployRules: %v len=%d", err, len(all))
	}
	id := all[0].ID
	if all[0].Platform != "win" || all[0].SuccessKeywords != "MINER:" {
		t.Fatalf("ListDeployRules 回读失败: %+v", all[0])
	}
	got, err := GetDeployRuleByID(db, id)
	if err != nil || got.Platform != "win" || got.SuccessKeywords != "MINER:" || got.Command != deployDefaultCmdWin {
		t.Fatalf("回读失败: %+v err=%v", got, err)
	}
	// PATCH 局部更新不应把 platform/success_keywords 清掉
	router := mux.NewRouter()
	router.HandleFunc("/api/deploy-rules/{id}", deployRulesUpdateHandler(db)).Methods("PATCH")
	req := httptest.NewRequest("PATCH", "/api/deploy-rules/"+strconv.FormatInt(id, 10), strings.NewReader(`{"enabled":false}`))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", rec.Code, rec.Body.String())
	}
	got3, err := GetDeployRuleByID(db, id)
	if err != nil || got3.Platform != "win" || got3.Enabled || got3.SuccessKeywords != "MINER:" {
		t.Fatalf("PATCH 后字段异常: %+v err=%v", got3, err)
	}
}

func TestWinInstallUninstallCommandHandlers(t *testing.T) {
	cfg := &Config{AgentToken: "TOKEN123", Port: 19527}
	router := mux.NewRouter()
	router.HandleFunc("/api/install-command-win", installCommandWinHandler(cfg)).Methods("GET")
	router.HandleFunc("/api/uninstall-command-win", uninstallCommandWinHandler(cfg)).Methods("GET")

	// 场景 1：经 CF 隧道（HTTPS）访问面板 → wss + 当前域名 /dl 自托管
	req := httptest.NewRequest("GET", "http://probe.shenping120.de5.net/api/install-command-win", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var di map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &di); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(di["command"], `YUFU_TOKEN="TOKEN123"`) ||
		!strings.Contains(di["command"], `YUFU_SERVER="wss://probe.shenping120.de5.net"`) ||
		!strings.Contains(di["command"], `YUFU_DL_BASE="https://probe.shenping120.de5.net/dl"`) ||
		!strings.Contains(di["command"], "https://probe.shenping120.de5.net/dl/install-agent.txt") ||
		strings.Contains(di["command"], "miner-relay.shenping120.de5.net") {
		t.Fatalf("Win 安装命令（CF 隧道）异常: %s", di["command"])
	}

	req2 := httptest.NewRequest("GET", "http://probe.shenping120.de5.net/api/uninstall-command-win", nil)
	req2.Header.Set("X-Forwarded-Proto", "https")
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	var du map[string]string
	if err := json.Unmarshal(rec2.Body.Bytes(), &du); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(du["command"], `YUFU_API_BASE="https://probe.shenping120.de5.net"`) ||
		!strings.Contains(du["command"], "https://probe.shenping120.de5.net/dl/uninstall-agent.txt") ||
		strings.Contains(du["command"], "miner-relay.shenping120.de5.net") {
		t.Fatalf("Win 卸载命令（CF 隧道）异常: %s", du["command"])
	}

	// 场景 2：普通 VPS 直连（HTTP，无 CF 隧道）→ ws://ip:port + 同地址 /dl
	req3 := httptest.NewRequest("GET", "http://1.2.3.4:19527/api/install-command-win", nil)
	rec3 := httptest.NewRecorder()
	router.ServeHTTP(rec3, req3)
	var di3 map[string]string
	if err := json.Unmarshal(rec3.Body.Bytes(), &di3); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(di3["command"], `YUFU_SERVER="ws://1.2.3.4:19527"`) ||
		!strings.Contains(di3["command"], `YUFU_DL_BASE="http://1.2.3.4:19527/dl"`) ||
		!strings.Contains(di3["command"], "http://1.2.3.4:19527/dl/install-agent.txt") {
		t.Fatalf("Win 安装命令（直连）异常: %s", di3["command"])
	}

	req4 := httptest.NewRequest("GET", "http://1.2.3.4:19527/api/uninstall-command-win", nil)
	rec4 := httptest.NewRecorder()
	router.ServeHTTP(rec4, req4)
	var du4 map[string]string
	if err := json.Unmarshal(rec4.Body.Bytes(), &du4); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(du4["command"], `YUFU_API_BASE="http://1.2.3.4:19527"`) ||
		!strings.Contains(du4["command"], "http://1.2.3.4:19527/dl/uninstall-agent.txt") {
		t.Fatalf("Win 卸载命令（直连）异常: %s", du4["command"])
	}
}
