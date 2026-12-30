package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

func TestZeroCPUConfirmed(t *testing.T) {
	mk := func(cpu float64, seen int64, online bool) AgentRow {
		return AgentRow{UUID: "u1", Online: online, CPU: cpu, LastSeen: seen}
	}
	var st cpuConfirmState
	var ok bool

	// 连续 3 次不同上报的近零读数才通过（前 2 次不通过，第 3 次通过并清零）
	for i, seen := range []int64{100, 110} {
		ok, st = zeroCPUConfirmed(mk(0, seen, true), st)
		if ok || st.count != i+1 {
			t.Fatalf("第 %d 次近零读数应仅记录不通过，实际 ok=%v st=%+v", i+1, ok, st)
		}
	}
	ok, st = zeroCPUConfirmed(mk(0.3, 120, true), st)
	if !ok || st.count != 0 {
		t.Fatalf("连续 3 次近零应通过并清零状态，实际 ok=%v st=%+v", ok, st)
	}

	// 同一 last_seen 不重复计数
	st = cpuConfirmState{}
	_, st = zeroCPUConfirmed(mk(0, 100, true), st)
	ok, st = zeroCPUConfirmed(mk(0, 100, true), st)
	if ok || st.count != 1 {
		t.Fatalf("同一上报不应重复计数，实际 ok=%v st=%+v", ok, st)
	}

	// CPU 回升 / 离线 → 清零确认进度
	ok, st = zeroCPUConfirmed(mk(0.5, 110, true), st)
	if ok || st.count != 0 {
		t.Fatalf("CPU 回升应清零确认进度，实际 ok=%v st=%+v", ok, st)
	}
	_, st = zeroCPUConfirmed(mk(0, 200, true), st)
	ok, st = zeroCPUConfirmed(mk(0, 210, false), st)
	if ok || st.count != 0 {
		t.Fatalf("离线应清零确认进度，实际 ok=%v st=%+v", ok, st)
	}

	// 近零区间覆盖 0~0.49%
	st = cpuConfirmState{}
	_, st = zeroCPUConfirmed(mk(0.49, 300, true), st)
	_, st = zeroCPUConfirmed(mk(0.1, 310, true), st)
	ok, _ = zeroCPUConfirmed(mk(0, 320, true), st)
	if !ok {
		t.Fatal("0~0.49% 应全部算近零读数")
	}
}

func TestXmrigIdleRedeployDBRoundTrip(t *testing.T) {
	db := testDB(t)
	r := &DeployRule{
		Name:              "僵死自愈",
		SourceGroups:      []string{"临时"},
		Command:           "bash setup.sh",
		Enabled:           true,
		Concurrency:       1,
		Timeout:           60,
		CheckXmrig:        true,
		XmrigIdleRedeploy: true,
		SelfHeal:          true,
		// cpu_max 故意留 0：近零僵死通道不绑定 cpu_max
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
		"name":                "僵死自愈",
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
		t.Fatalf("创建规则应成功（cpu_max=0 + 僵死自愈），实际 %d: %s", w.Code, w.Body.String())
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
