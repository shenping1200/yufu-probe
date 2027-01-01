package main

import (
	"log"
	"strings"
)

// 新挖矿脚本（setup.sh，CF 中继版）的输出特征。
// 只有命中这个签名时才启用新脚本专属的成功判定；
// v4.sh / v5.sh / karken.sh 等老版本输出不含此签名，
// 完全沿用原有的「退出码 + success_keywords」逻辑，互不干扰。
const cfrelayDeploySignature = "[矿机部署] 开始时间:"

// Windows 挖矿脚本（win-boot.txt + win-mine-cf-proxy.ps1）的输出特征。
// 只有命中这个签名时才启用 Windows 专属的成功判定，不影响 Linux 规则与老脚本。
const winDeploySignature = "===== MINER:"

const (
	cfrelaySuccessJob   = "new job from 127.0.0.1:3333"
	cfrelayFailNoJob    = "矿池回包: 尚未收到"
	cfrelayFailDownload = "[X] 下载"
	// deployHardFailMarker 是各版本挖矿脚本通用的失败标记。
	// 必须全局拦截：Windows 预检在打印 "===== MINER:" 之前就可能 [X] 退出，
	// 此时脚本专属判定不会触发，若退出码又被上层吞掉就会误判成功。
	deployHardFailMarker = "[X]"
)

// deploySuccess 是自动部署的统一成功判定入口。
// 判定顺序（严格向后兼容）：
//  1. 原有逻辑：status=ok 且 exit_code=0；
//  2. 原有实验特性：规则配置了 success_keywords 时，输出需包含全部关键词（逗号分隔）；
//  3. 新增：识别到 CF 中继版挖矿脚本输出时，额外要求三项进程 PID 有效且已收到矿池 new job。
func deploySuccess(res ExecResult, successKeywords string) bool {
	if res.Status != "ok" || res.ExitCode != 0 {
		return false
	}
	// 一键启动脚本所有下载源都失败、以及各版本脚本打印 [X] 的硬失败标记，与脚本签名无关
	if strings.Contains(res.Stdout, "ALL_SRC_FAILED") || strings.Contains(res.Stdout, deployHardFailMarker) {
		log.Printf("[deploy] 机器 %s 输出出现硬失败标记，判失败（status=%s exit=%d）",
			res.UUID, res.Status, res.ExitCode)
		return false
	}
	if successKeywords != "" {
		for _, kw := range strings.Split(successKeywords, ",") {
			kw = strings.TrimSpace(kw)
			if kw == "" {
				continue
			}
			if !strings.Contains(res.Stdout, kw) {
				log.Printf("[deploy] 机器 %s 输出缺少成功关键词 %q，判失败（status=%s exit=%d）",
					res.UUID, kw, res.Status, res.ExitCode)
				return false
			}
		}
	}
	if strings.Contains(res.Stdout, cfrelayDeploySignature) && !cfrelayDeployOK(res.Stdout) {
		log.Printf("[deploy] 机器 %s CF 中继挖矿脚本未收到矿池任务或进程未就绪，判失败（status=%s exit=%d）",
			res.UUID, res.Status, res.ExitCode)
		return false
	}
	if strings.Contains(res.Stdout, winDeploySignature) && !winDeployOK(res.Stdout) {
		log.Printf("[deploy] 机器 %s Windows 挖矿脚本服务未就绪或有失败标记，判失败（status=%s exit=%d）",
			res.UUID, res.Status, res.ExitCode)
		return false
	}
	return true
}

// winDeployOK 校验 Windows 挖矿脚本是否真的部署成功：
// 必须无下载失败标记，且 CfRelay 与 XmrMiner 两个服务都处于 Running 状态。
func winDeployOK(stdout string) bool {
	if strings.Contains(stdout, "ALL_SRC_FAILED") || strings.Contains(stdout, "[X]") {
		return false
	}
	okRelay, okMiner := false, false
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "CfRelay") && strings.Contains(line, "Running") {
			okRelay = true
		}
		if strings.HasPrefix(line, "XmrMiner") && strings.Contains(line, "Running") {
			okMiner = true
		}
	}
	return okRelay && okMiner
}

// cfrelayDeployOK 校验 CF 中继版挖矿脚本是否真的部署成功。
// 必须同时满足：收到矿池 new job、没有失败标记、中继/守护/挖矿三项 PID 都是数字。
func cfrelayDeployOK(stdout string) bool {
	if !strings.Contains(stdout, cfrelaySuccessJob) {
		return false
	}
	if strings.Contains(stdout, cfrelayFailNoJob) || strings.Contains(stdout, cfrelayFailDownload) {
		return false
	}
	for _, label := range []string{"中继PID :", "守护PID :", "挖矿PID :"} {
		val := ""
		for _, line := range strings.Split(stdout, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, label) {
				val = strings.TrimSpace(strings.TrimPrefix(line, label))
				break
			}
		}
		if !isAllDigits(val) {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
