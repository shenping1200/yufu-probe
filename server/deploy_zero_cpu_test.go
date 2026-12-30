package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

func TestXmrigInspectDecision(t *testing.T) {
	cases := []struct {
		name   string
		res    ExecResult
		deploy bool
	}{
		{"无进程直接部署", ExecResult{Status: "ok", ExitCode: 0, Stdout: "XMRIG_NONE\r\n"}, true},
		{"进程在但 CPU 0 部署", ExecResult{Status: "ok", ExitCode: 0, Stdout: "XMRIG_CPU=0\r\n"}, true},
		{"进程在 CPU 5 部署", ExecResult{Status: "ok", ExitCode: 0, Stdout: "XMRIG_CPU=5\r\n"}, true},
		{"进程在 CPU 19 部署", ExecResult{Status: "ok", ExitCode: 0, Stdout: "XMRIG_CPU=19\r\n"}, true},
		{"进程在 CPU 20 跳过", ExecResult{Status: "ok", ExitCode: 0, Stdout: "XMRIG_CPU=20\r\n"}, false},
		{"进程在 CPU 380 跳过", ExecResult{Status: "ok", ExitCode: 0, Stdout: "XMRIG_CPU=380\r\n"}, false},
		{"检查超时跳过", ExecResult{Status: "timeout"}, false},
		{"检查失败跳过", ExecResult{Status: "error", Error: "开 shell 失败"}, false},
		{"输出不可识别跳过", ExecResult{Status: "ok", Stdout: "bash: pgrep: command not found"}, false},
		{"读数无法解析跳过", ExecResult{Status: "ok", Stdout: "XMRIG_CPU=abc"}, false},
	}
	for _, tc := range cases {
		got, why := xmrigInspectDecision(tc.res)
		if got != tc.deploy {
			t.Fatalf("%s: 期望 deploy=%v，实际 deploy=%v（%s）", tc.name, tc.deploy, got, why)
		}
	}
}

func TestXmrigIdleRedeployDBRoundTrip(t *testing.T) {
	db := testDB(t)
	r := &DeployRule{
		Name:              "进程精查补部署",
		SourceGroups:      []string{"临时"},
		Command:           "bash setup.sh",
		Enabled:           true,
		Concurrency:       1,
		Timeout:           60,
		CheckXmrig:        true,
		XmrigIdleRedeploy: true,
		SelfHeal:          true,
		// cpu_max 故意留 0：进程精查不绑定 cpu_max
	}
	if err := CreateDeployRule(db, r, "pw"); err != nil {
		t.Fatalf("CreateDeployRule: %v", err)
	}
	rules, err := ListDeployRules(db)
	if err != nil || len(rules) != 1 {
		t.Fatalf("ListDeployRules: %v len=%d", err, len(rules))
	}
	if !rules[0].XmrigIdleRedeploy || !rules[0].CheckXmrig || rules[0].CPUMax != 0 {
		t.Fatalf("新建规则字段回读不一致: %+v", rules[0])
	}
	got, err := GetDeployRuleByID(db, rules[0].ID)
	if err != nil || !got.XmrigIdleRedeploy {
		t.Fatalf("GetDeployRuleByID: %v %+v", err, got)
	}

	// 局部更新（只改 enabled）不得误清 xmrig_idle_redeploy
	got.Enabled = false
	if err := UpdateDeployRule(db, got.ID, got, nil); err != nil {
		t.Fatalf("UpdateDeployRule: %v", err)
	}
	got2, err := GetDeployRuleByID(db, got.ID)
	if err != nil || got2.Enabled || !got2.XmrigIdleRedeploy {
		t.Fatalf("局部更新后字段异常: %v %+v", err, got2)
	}

	// 关闭开关
	got2.XmrigIdleRedeploy = false
	got2.Enabled = true
	if err := UpdateDeployRule(db, got2.ID, got2, nil); err != nil {
		t.Fatalf("UpdateDeployRule(off): %v", err)
	}
	got3, err := GetDeployRuleByID(db, got2.ID)
	if err != nil || got3.XmrigIdleRedeploy {
		t.Fatalf("关闭开关失败: %v %+v", err, got3)
	}
}

func TestXmrigIdleRedeployAPI(t *testing.T) {
	db := testDB(t)
	router := mux.NewRouter()
	router.HandleFunc("/api/deploy-rules", deployRulesCreateHandler(db)).Methods("POST")
	router.HandleFunc("/api/deploy-rules/{id}", deployRulesUpdateHandler(db)).Methods("PATCH")

	body := map[string]any{
		"name":                "进程精查补部署",
		"source_groups":       []string{"临时"},
		"command":             "bash setup.sh",
		"enabled":             true,
		"concurrency":         1,
		"timeout":             60,
		"cpu_max":             0,
		"check_xmrig":         true,
		"xmrig_idle_redeploy": true,
		"self_heal":           false,
		"password":            "pw",
	}
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("POST", "/api/deploy-rules", bytes.NewReader(b)))
	if w.Code != http.StatusOK {
		t.Fatalf("创建规则应成功（cpu_max=0 + 进程精查），实际 %d: %s", w.Code, w.Body.String())
	}
	rules, _ := ListDeployRules(db)
	if len(rules) != 1 || !rules[0].XmrigIdleRedeploy {
		t.Fatalf("API 创建后字段未生效: %+v", rules)
	}

	// PATCH 只切启用，不能丢开关
	patch := []byte(`{"enabled": false}`)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("PATCH", "/api/deploy-rules/1", bytes.NewReader(patch)))
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH 应成功，实际 %d: %s", w.Code, w.Body.String())
	}
	got, _ := GetDeployRuleByID(db, rules[0].ID)
	if got.Enabled || !got.XmrigIdleRedeploy || !got.CheckXmrig {
		t.Fatalf("PATCH 后字段异常: %+v", got)
	}

	// 显式关闭新开关
	patch = []byte(`{"enabled": true, "xmrig_idle_redeploy": false}`)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("PATCH", "/api/deploy-rules/1", bytes.NewReader(patch)))
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH 关闭开关应成功，实际 %d: %s", w.Code, w.Body.String())
	}
	got, _ = GetDeployRuleByID(db, rules[0].ID)
	if got.XmrigIdleRedeploy {
		t.Fatalf("显式关闭新开关失败: %+v", got)
	}
}
