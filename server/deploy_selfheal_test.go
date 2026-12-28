package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestSelfHealPendingIncludesDone(t *testing.T) {
	db := testDB(t)
	insert := func(uuid, ds string, online int) {
		if _, err := db.Exec(`INSERT INTO agents (uuid, group_name, online, deploy_state, last_seen) VALUES (?,'g1',?,?,1)`, uuid, online, ds); err != nil {
			t.Fatal(err)
		}
	}
	insert("done1", "done", 1)
	insert("pend1", "pending", 1)
	insert("fail1", "failed", 1)
	insert("off1", "done", 0)

	got, err := pendingDeployUUIDs(db, []string{"g1"}, true)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]bool{}
	for _, u := range got {
		m[u] = true
	}
	if !m["done1"] || !m["pend1"] || !m["fail1"] || m["off1"] || len(m) != 3 {
		t.Fatalf("自愈模式应包含 done/pending/failed 的在线机器、排除离线，实际 %v", got)
	}
}

func TestSelfHealCooldown(t *testing.T) {
	now := time.Now()
	cd := map[string]time.Time{}
	if !selfHealReady("1\x00u", cd, now) {
		t.Fatal("无冷却记录时应允许部署")
	}
	cd["1\x00u"] = now.Add(deploySelfHealCooldown)
	if selfHealReady("1\x00u", cd, now.Add(30*time.Second)) {
		t.Fatal("冷却期内不应允许部署")
	}
	if !selfHealReady("1\x00u", cd, now.Add(deploySelfHealCooldown+time.Second)) {
		t.Fatal("冷却结束后应允许部署")
	}
	if !selfHealReady("1\x00other", cd, now.Add(time.Second)) {
		t.Fatal("其他机器不应受本机冷却影响")
	}
}

func TestSelfHealRuleValidation(t *testing.T) {
	os.Setenv(deployKeyEnv, "test-key-123")
	defer os.Unsetenv(deployKeyEnv)
	db := testDB(t)
	router := newmux()
	router.Handle("/api/deploy-rules", deployRulesCreateHandler(db))
	router.Handle("/api/deploy-rules/{id}", deployRulesUpdateHandler(db))

	// 自愈模式未设 CPU 上限 → 400
	bad, _ := json.Marshal(map[string]any{
		"name": "bad", "command": "echo ok", "password": "pw",
		"self_heal": true, "cpu_max": 0,
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/api/deploy-rules", bytes.NewReader(bad)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("自愈模式无 CPU 上限应 400，实际 %d", rec.Code)
	}

	// 正常创建自愈规则：并发数必须保留用户手动值 1，不被硬编码覆盖
	good, _ := json.Marshal(map[string]any{
		"name": "heal", "source_groups": []string{"g1"}, "command": "echo ok", "password": "pw",
		"self_heal": true, "cpu_max": 15.0, "check_xmrig": true, "concurrency": 1,
	})
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest("POST", "/api/deploy-rules", bytes.NewReader(good)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("创建应 200，实际 %d: %s", rec2.Code, rec2.Body.String())
	}
	rules, _ := ListDeployRules(db)
	if len(rules) != 1 || !rules[0].SelfHeal || rules[0].CPUMax != 15 || !rules[0].CheckXmrig || rules[0].Concurrency != 1 {
		t.Fatalf("自愈规则字段/并发数保存异常: %+v", rules)
	}
	id := rules[0].ID

	// 只发 enabled 切换，不得清掉 self_heal / cpu_max / concurrency
	tog, _ := json.Marshal(map[string]any{"enabled": false})
	rec3 := httptest.NewRecorder()
	router.ServeHTTP(rec3, httptest.NewRequest("PATCH", fmt.Sprintf("/api/deploy-rules/%d", id), bytes.NewReader(tog)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d", rec3.Code)
	}
	got, _ := GetDeployRuleByID(db, id)
	if !got.SelfHeal || got.CPUMax != 15 || got.Concurrency != 1 {
		t.Fatalf("toggle 误清自愈配置/并发数: %+v", got)
	}

	// 把 cpu_max 清成 0 但保留 self_heal → 400
	bad2, _ := json.Marshal(map[string]any{"cpu_max": 0})
	rec4 := httptest.NewRecorder()
	router.ServeHTTP(rec4, httptest.NewRequest("PATCH", fmt.Sprintf("/api/deploy-rules/%d", id), bytes.NewReader(bad2)))
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("自愈模式清掉 CPU 上限应 400，实际 %d", rec4.Code)
	}
}
