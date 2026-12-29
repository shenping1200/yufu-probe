package main

import "testing"

const cfrelayOKOutput = `============================================================
 [矿机部署] 开始时间: 2026-12-29 21:11:17
 主机: ta-sandbox-n-65h25  用户: teleagent  架构: x86_64
 中继: wss://miner-relay.shenping120.de5.net/relay
[1/7] 检查 cfrelay 客户端...
[7/7] 验证矿池连接（最多等 60 秒）...
------------------------------------------------------------
 中继PID : 33182
 守护PID : 33176
 挖矿PID : 33262
 矿池地址: stratum+tcp://127.0.0.1:3333
 矿池回包: [2026-12-29 21:11:57.468]  net      new job from 127.0.0.1:3333 diff 100001 algo rx/0 height 3838581 (88 tx)
 完成时间: 2026-12-29 21:12:00
============================================================`

const legacyV5Output = `SRC=179.254.94.250
[v5] 自检通过
[2026-12-29 12:00:00] net new job from 209.38.61.60:3333 diff 100001`

func TestDeploySuccessLegacyVersionUnchanged(t *testing.T) {
	// 老版本 v5.sh：不看输出标记，退出码 0 即成功
	if !deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: legacyV5Output}, "") {
		t.Fatal("legacy v5 exit=0 should succeed")
	}
	// 老版本带假成功输出但退出码非 0：仍判失败
	if deploySuccess(ExecResult{Status: "ok", ExitCode: 1, Stdout: legacyV5Output}, "") {
		t.Fatal("legacy exit!=0 should fail")
	}
	// 老版本超时/离线：仍判失败
	if deploySuccess(ExecResult{Status: "timeout", ExitCode: 0, Stdout: legacyV5Output}, "") {
		t.Fatal("legacy timeout should fail")
	}
	if deploySuccess(ExecResult{Status: "offline", ExitCode: 0, Stdout: ""}, "") {
		t.Fatal("legacy offline should fail")
	}
	// 老版本 + success_keywords：关键词齐全成功、缺失失败
	if !deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: legacyV5Output}, "[v5] 自检通过,new job") {
		t.Fatal("legacy keywords present should succeed")
	}
	if deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: legacyV5Output}, "[v5] 自检通过,不存在关键词") {
		t.Fatal("legacy keyword missing should fail")
	}
}

func TestDeploySuccessCFRelayVersion(t *testing.T) {
	base := ExecResult{Status: "ok", ExitCode: 0, Stdout: cfrelayOKOutput}
	if !deploySuccess(base, "") {
		t.Fatal("cfrelay full success output should succeed")
	}
	// 规则配置了 success_keywords 时，新旧两层判定同时生效
	if !deploySuccess(base, "new job from 127.0.0.1:3333") {
		t.Fatal("cfrelay with matching keyword should succeed")
	}
	if deploySuccess(base, "不存在的关键词") {
		t.Fatal("cfrelay with missing keyword should fail")
	}

	cases := []struct {
		name string
		out  string
	}{
		{"60秒内未收到矿池任务", " [矿机部署] 开始时间: 2026-12-29 21:11:17\n 中继PID : 897\n 守护PID : 891\n 挖矿PID : 926\n 矿池回包: 尚未收到（可稍后查看 ~/xmr/miner.log）"},
		{"下载失败", " [矿机部署] 开始时间: 2026-12-29 21:11:17\n [X] 下载 cfrelay 失败\n 中继PID : 1\n 守护PID : 2\n 挖矿PID : 3\n 矿池回包: new job from 127.0.0.1:3333"},
		{"缺少挖矿PID", " [矿机部署] 开始时间: 2026-12-29 21:11:17\n 中继PID : 33182\n 守护PID : 33176\n 挖矿PID : \n 矿池回包: new job from 127.0.0.1:3333"},
		{"PID非数字", " [矿机部署] 开始时间: 2026-12-29 21:11:17\n 中继PID : 33182\n 守护PID : none\n 挖矿PID : 33262\n 矿池回包: new job from 127.0.0.1:3333"},
		{"缺少矿池回包", " [矿机部署] 开始时间: 2026-12-29 21:11:17\n 中继PID : 33182\n 守护PID : 33176\n 挖矿PID : 33262"},
		{"钱包被拒", " [矿机部署] 开始时间: 2026-12-29 21:11:17\n 中继PID : 33182\n 守护PID : 33176\n 挖矿PID : 33262\n 矿池回包: error: \"User not found.\""},
	}
	for _, c := range cases {
		if deploySuccess(ExecResult{Status: "ok", ExitCode: 0, Stdout: c.out}, "") {
			t.Errorf("cfrelay case %q should fail despite exit=0", c.name)
		}
	}
}
