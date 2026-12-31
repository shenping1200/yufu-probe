package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

// termSession 记录一个活动终端会话：桥接「浏览器终端 WS」与「目标 agent WS」
type termSession struct {
	browser *Client // 浏览器终端连接（用 send 通道推送数据）
	uuid    string  // 目标客户端 uuid
	agent   *Client // 目标 agent 连接
	mu      sync.Mutex
	pending []byte // 跨帧未拼齐的 UTF-8 尾部字节（Windows 管道按 4KB 分片可能截断汉字）
}

// splitUTF8Tail 把一段输出拆成「可安全显示的前缀」和「末尾未拼齐的 UTF-8 字节」。
// Windows 管道不像 Linux 伪终端那样按行缓存，agent 每读 4KB 就发一帧，
// 一个汉字的 3 个字节可能被切在两帧里；浏览器逐帧解码会解码失败并露出乱码。
// 服务端按会话暂存末尾不足一个完整字符的字节，等下一帧拼齐后再一起下发。
func splitUTF8Tail(b []byte) (valid, tail []byte) {
	if utf8.Valid(b) {
		return b, nil
	}
	// 从头逐个字符解码，停在第一个「不完整或非法」的字节处；
	// 前面的完整字符都可以安全显示，余下不足一字的字节暂存等下一帧补齐。
	i := 0
	for i < len(b) {
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			break
		}
		i += size
	}
	return b[:i], b[i:]
}

var (
	termMu       sync.RWMutex
	termSessions = make(map[string]*termSession)
)

func registerTerm(sid string, ts *termSession) {
	termMu.Lock()
	termSessions[sid] = ts
	termMu.Unlock()
}

func unregisterTerm(sid string) *termSession {
	termMu.Lock()
	ts := termSessions[sid]
	delete(termSessions, sid)
	termMu.Unlock()
	if ts != nil {
		// 会话结束时把残留的半截字节用替换字符兜底发出，避免丢最后几个字符
		ts.mu.Lock()
		left := ts.pending
		ts.pending = nil
		ts.mu.Unlock()
		if len(left) > 0 {
			clean := bytes.ToValidUTF8(left, []byte("\uFFFD"))
			ts.browser.writeJSON(map[string]string{"action": "data", "data": base64.StdEncoding.EncodeToString(clean)})
		}
	}
	return ts
}

func findTerm(sid string) *termSession {
	termMu.RLock()
	defer termMu.RUnlock()
	return termSessions[sid]
}

// writeJSON 把 v 序列化后同步写给该连接（带写锁，保证单写者）。
// 终端浏览器连接走这条路径（而非 send 通道 + writePump），原因：
//  1. 认证阶段发送 error/ready 后 handler 会立即 return 并关闭连接，
//     若走异步 send 通道，writePump 还没把消息刷出去连接就被关掉，浏览器收不到 error；
//  2. forwardShellData / notifyAgentGone 已在另一 goroutine 用 safeWrite 写同一连接，
//     gorilla websocket 要求「单并发写者」，不能再叠加一个 writePump 写者。
func (c *Client) writeJSON(v interface{}) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.safeWrite(b)
}

// forwardShellData 由 agentWSHandler 在收到 agent 的 shell_data 时调用：
// 按会话 id 找到对应浏览器，先拼齐跨帧截断的 UTF-8 字符，再 base64 编码下发。
func forwardShellData(session, dataB64 string) {
	ts := findTerm(session)
	if ts == nil {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil {
		// 解码失败时原样透传，维持旧行为，不阻断终端
		ts.browser.writeJSON(map[string]string{"action": "data", "data": dataB64})
		return
	}
	ts.mu.Lock()
	buf := append(ts.pending, raw...)
	valid, tail := splitUTF8Tail(buf)
	if len(tail) > 4 {
		// 含非法字节，不能无限缓存：用替换字符兜底后全部发出
		valid = bytes.ToValidUTF8(buf, []byte("\uFFFD"))
		tail = nil
	}
	if len(tail) > 0 {
		ts.pending = append([]byte(nil), tail...)
	} else {
		ts.pending = nil
	}
	ts.mu.Unlock()
	if len(valid) > 0 {
		ts.browser.writeJSON(map[string]string{"action": "data", "data": base64.StdEncoding.EncodeToString(valid)})
	}
}

// notifyAgentGone 在 agent 断开时调用：关闭该 agent 名下所有活动终端，通知浏览器会话结束。
func notifyAgentGone(agentUUID string) {
	termMu.RLock()
	var sids []string
	for sid, ts := range termSessions {
		if ts.uuid == agentUUID {
			sids = append(sids, sid)
		}
	}
	termMu.RUnlock()
	for _, sid := range sids {
		ts := unregisterTerm(sid)
		if ts != nil {
			ts.browser.writeJSON(map[string]string{"action": "ended", "message": "客户端已断开，会话结束"})
		}
	}
}

// terminalWSHandler 浏览器侧的 Web SSH 终端网关（需登录）。
// 协议（浏览器↔服务端）：
//
//	进：{"action":"auth","password":"...","cols":80,"rows":24}（首条）
//	    {"action":"input","data":"<base64>"}                    键盘输入
//	    {"action":"resize","cols":,"rows":}                     窗口缩放
//	出：{"action":"ready"} / {"action":"data","data":"<base64>"} / {"action":"error","message":..} / {"action":"ended","message":..}
func terminalWSHandler(cfg *Config, db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetUUID := mux.Vars(r)["uuid"]
		ip := clientIP(r, cfg.trustedNets)

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		client := &Client{hub: hub, conn: conn, send: make(chan []byte, 64), role: "terminal"}
		defer conn.Close()

		// 读取首条鉴权消息
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var auth struct {
			Action   string `json:"action"`
			Password string `json:"password"`
			Cols     int    `json:"cols"`
			Rows     int    `json:"rows"`
		}
		if err := json.Unmarshal(data, &auth); err != nil || auth.Action != "auth" {
			client.writeJSON(map[string]string{"action": "error", "message": "协议错误：首条消息应为 auth"})
			return
		}

		// 目标客户端必须在线（已登记 agent 连接）
		agent := hub.findAgent(targetUUID)
		if agent == nil {
			client.writeJSON(map[string]string{"action": "error", "message": "该客户端当前不在线，无法连接 Web SSH"})
			return
		}

		// 锁定检查（落盘持久化，24h 自动解）
		_, lockedUntil, _ := GetSSHLock(db, targetUUID, ip)
		now := time.Now().Unix()
		if lockedUntil > now {
			remain := lockedUntil - now
			client.writeJSON(map[string]string{"action": "error", "message": fmt.Sprintf("SSH 已被锁定，请 %d 秒后重试（或管理员解锁）", remain)})
			return
		}

		// 密码校验（统一走 effectiveSSHPassword：显式 ssh_password 优先；
		// admin.password 为 bcrypt 哈希时不再当作明文回退，避免 V5-1 故障）
		eff := effectiveSSHPassword(cfg)
		// V6-1 回归修复：effectiveSSHPassword 在「bcrypt 哈希 + 未配 ssh_password」时返回空串，
		// 若仅用 `!=` 比较，提交空口令即可绕过鉴权直连 root shell。空串必须显式拒绝，
		// 并给出明确提示（不再误触发 24h 锁定，便于运维定位「未配置 ssh_password」）。
		if eff == "" {
			client.writeJSON(map[string]string{"action": "error", "message": "Web SSH 未配置密码（server.yaml 未设置 ssh_password），功能不可用；请显式设置 ssh_password 后再使用"})
			return
		}
		if auth.Password != eff {
			locked, until, _ := RecordSSHFailure(db, targetUUID, ip)
			if locked {
				client.writeJSON(map[string]string{"action": "error", "message": fmt.Sprintf("错误次数过多，SSH 已锁定 24 小时（剩余 %d 秒）", until-now)})
			} else {
				fail, _, _ := GetSSHLock(db, targetUUID, ip)
				left := 5 - fail
				if left < 0 {
					left = 0
				}
				client.writeJSON(map[string]string{"action": "error", "message": fmt.Sprintf("SSH 密码错误（还可尝试 %d 次，错误过多将锁定 24 小时）", left)})
			}
			return
		}

		// 成功：清零失败计数 + 审计
		ResetSSHLock(db, targetUUID, ip)
		log.Printf("[audit] ssh 鉴权成功：来源 %s 机器 %s", ip, targetUUID)

		// 生成会话 id，登记桥接
		sid := uuid.NewString()
		registerTerm(sid, &termSession{browser: client, uuid: targetUUID, agent: agent})
		defer unregisterTerm(sid)

		// 通知 agent 开 shell（约定 cols/rows，缺省 80x24）
		if auth.Cols <= 0 {
			auth.Cols = 80
		}
		if auth.Rows <= 0 {
			auth.Rows = 24
		}
		openMsg, _ := json.Marshal(map[string]interface{}{
			"action":  "shell_open",
			"session": sid,
			"cols":    auth.Cols,
			"rows":    auth.Rows,
		})
		if err := agent.safeWrite(openMsg); err != nil {
			client.writeJSON(map[string]string{"action": "error", "message": "无法通知客户端开启终端：" + err.Error()})
			return
		}
		client.writeJSON(map[string]string{"action": "ready"})

		// 桥接浏览器输入 -> agent
		for {
			_, bdata, err := conn.ReadMessage()
			if err != nil {
				break
			}
			var m struct {
				Action string `json:"action"`
				Data   string `json:"data"`
				Cols   int    `json:"cols"`
				Rows   int    `json:"rows"`
			}
			if json.Unmarshal(bdata, &m) != nil {
				continue
			}
			switch m.Action {
			case "input":
				fwd, _ := json.Marshal(map[string]string{"action": "shell_input", "session": sid, "data": m.Data})
				if err := agent.safeWrite(fwd); err != nil {
					return
				}
			case "resize":
				fwd, _ := json.Marshal(map[string]interface{}{"action": "shell_resize", "session": sid, "cols": m.Cols, "rows": m.Rows})
				agent.safeWrite(fwd) // 失败不影响主流程
			}
		}

		// 浏览器断开：通知 agent 关闭 shell
		closeMsg, _ := json.Marshal(map[string]string{"action": "shell_close", "session": sid})
		agent.safeWrite(closeMsg)
	}
}

// unlockHandler 手动解除 SSH 锁定（需登录）。
// body: {"uuid":"..."} 解锁单台；不传 uuid 则解除全部（运维兜底）。
func unlockHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UUID string `json:"uuid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.UUID != "" {
			if err := UnlockSSH(db, req.UUID); err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			log.Printf("[ssh] 已手动解锁 %s", req.UUID)
		} else {
			if err := UnlockAllSSH(db); err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			log.Printf("[ssh] 已一键解除全部 SSH 锁定")
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}
