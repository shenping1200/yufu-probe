package main

import "testing"

// 同 uuid 新连接替换旧连接后，旧连接退出不得删掉新连接的登记，
// 否则会出现「面板心跳在线但 Web SSH 报不在线」。
func TestHubReplaceAndIdentityRemove(t *testing.T) {
	h := NewHub()
	old := &Client{role: "agent"}
	cur := &Client{role: "agent"}
	const uuid = "e0eef981-2b7f-4b46-a50c-5803e99d148c"

	if got := h.replaceAgent(uuid, old); got != nil {
		t.Fatalf("首次登记不应返回旧连接")
	}
	if h.findAgent(uuid) != old {
		t.Fatalf("首次登记后应找到旧连接")
	}
	if got := h.replaceAgent(uuid, cur); got != old {
		t.Fatalf("重复登记应返回被替换的旧连接")
	}
	if h.findAgent(uuid) != cur {
		t.Fatalf("重复登记后应找到新连接")
	}

	// 旧连接断开：身份不匹配，删除应失败且新连接仍在
	if h.removeAgent(uuid, old) {
		t.Fatalf("旧连接注销不应成功")
	}
	if h.findAgent(uuid) != cur {
		t.Fatalf("旧连接注销误删了新连接登记")
	}

	// 新连接真正断开：应成功注销
	if !h.removeAgent(uuid, cur) {
		t.Fatalf("当前连接注销应成功")
	}
	if h.findAgent(uuid) != nil {
		t.Fatalf("注销后应查不到连接")
	}
}

func TestHubRemoveAgentRequiresRegisteredClient(t *testing.T) {
	h := NewHub()
	cur := &Client{role: "agent"}
	other := &Client{role: "agent"}
	const uuid = "11111111-2222-3333-4444-555555555555"

	h.replaceAgent(uuid, cur)
	if h.removeAgent(uuid, other) {
		t.Fatalf("未登记的连接不应能注销该 uuid")
	}
	if h.findAgent(uuid) != cur {
		t.Fatalf("非法注销改动了连接表")
	}
}
