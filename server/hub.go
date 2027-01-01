package main

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Client 表示一个 WebSocket 连接
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte
	role string // "agent" | "viewer" | "terminal"
	// writeMu 保护对 conn 的并发写（同一 agent 连接可能被多个终端会话同时写入，
	// 例如同一客户端同时开多个 Web SSH）。viewer/terminal 走 send 通道由 writePump 单协程写出，无需此锁。
	writeMu sync.Mutex
	// closeOnce 保证 send 通道只被关闭一次；viewer 断开时关闭它使 writePump 的 range 循环退出，
	// 否则 goroutine 会永久阻塞在空通道上（#6 goroutine 泄漏）。
	closeOnce sync.Once
	// lastRead 最后成功读取时间（UnixNano），看门狗用：agent 连接若长时间无任何读活动
	// （对端消失但写缓冲仍接受、safePing 不报错），由 ping 协程主动关闭，避免 goroutine 永久泄漏。
	lastRead atomic.Int64
	// platform 由 agent 首次上报的 platform/os 填充，用于区分 Linux 与 Windows 终端/命令下发方式。
	platform atomic.Value // string
}

func (c *Client) setPlatform(plat, osName string) {
	v := strings.ToLower(strings.TrimSpace(plat + " " + osName))
	c.platform.Store(v)
}

func (c *Client) isWindows() bool {
	v, _ := c.platform.Load().(string)
	return strings.Contains(v, "windows")
}

// Hub 管理所有 viewer（浏览器）连接，负责向它们广播实时数据；
// 同时维护按 uuid 登记的 agent 连接，供 Web SSH 终端网关按 uuid 找到目标客户端并下发指令。
type Hub struct {
	mu      sync.RWMutex
	viewers map[*Client]struct{}
	agents  map[string]*Client // uuid -> agent WS 连接
}

// NewHub 创建 Hub
func NewHub() *Hub {
	return &Hub{
		viewers: make(map[*Client]struct{}),
		agents:  make(map[string]*Client),
	}
}

func (h *Hub) addViewer(c *Client) {
	h.mu.Lock()
	h.viewers[c] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) removeViewer(c *Client) {
	h.mu.Lock()
	delete(h.viewers, c)
	h.mu.Unlock()
}

// HasViewers 返回当前是否有浏览器（viewer）连接。
// 用于广播门控（P0 性能修复）：无人观看实时面板时，跳过全量快照的拷贝与 JSON 序列化，
// 避免每秒白烧 CPU（原本即使无人看，main.go 的 1Hz ticker 也每秒序列化约 1MB 快照）。
func (h *Hub) HasViewers() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.viewers) > 0
}

// replaceAgent 把一台客户端的 WS 连接登记到 uuid 下（终端网关据此找到目标 agent），
// 并返回被替换掉的旧连接（若有）。同一 uuid 出现新连接时（隧道抖动/重连/双进程），
// 调用方应主动关闭旧连接，避免两条连接并存互相抢占。
func (h *Hub) replaceAgent(uuid string, c *Client) *Client {
	h.mu.Lock()
	old := h.agents[uuid]
	h.agents[uuid] = c
	h.mu.Unlock()
	return old
}

// removeAgent 注销某 uuid 的 agent 连接；仅当 c 仍是当前登记的连接时才删除，
// 并返回是否真正注销。身份校验是必需的：旧连接断开时若不做判断，会把同 uuid
// 新连接的登记一并删掉，造成「面板心跳在线但 Web SSH 报不在线」。
func (h *Hub) removeAgent(uuid string, c *Client) bool {
	h.mu.Lock()
	cur, ok := h.agents[uuid]
	matched := ok && cur == c
	if matched {
		delete(h.agents, uuid)
	}
	h.mu.Unlock()
	return matched
}

// findAgent 按 uuid 找到在线客户端的 WS 连接；不在或离线返回 nil
func (h *Hub) findAgent(uuid string) *Client {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.agents[uuid]
}

// BroadcastToViewers 向所有已连接的 viewer 推送消息。
//
// 推送的是「全量最新状态快照」，语义上只有最后一帧有价值——晚到的旧帧不仅
// 无用，还会把界面打回过期状态。因此当 viewer 的发送队列已满（弱网 / 机器多
// 导致单帧近 1MB，客户端消费不过来）时，采取 drop-oldest：
// 丢掉队列里最旧的一帧，把最新帧挤进去。
//
// 这里原先是 drop-newest（满了就 default 丢弃当前帧），方向恰好反了：
// 队列里会一直压着一批陈旧快照慢慢外推，管理员改完分组后，先收到的是
// 「改动之前」生成的旧帧，界面上机器会跳回原分组，要等整队旧帧排空才生效。
func (h *Hub) BroadcastToViewers(payload []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.viewers {
		select {
		case c.send <- payload:
		default:
			// 队列已满：先弹掉最旧的一帧，再尝试放入最新帧。
			// 两步都用非阻塞写法，避免 writePump 正好消费时相互卡住。
			select {
			case <-c.send:
			default:
			}
			select {
			case c.send <- payload:
			default:
			}
		}
	}
}

// safeWrite 带锁地写一条文本消息，避免多个 goroutine 同时写同一 agent 连接
func (c *Client) safeWrite(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
	defer c.conn.SetWriteDeadline(time.Time{})
	return c.conn.WriteMessage(websocket.TextMessage, payload)
}

// safePing 带锁发送 Ping 控制帧，与 safeWrite 共用 writeMu 保证单写者（#7）。
// 写前设置写超时、写后清除，避免对端不读时永久阻塞并持有 writeMu 卡死该 agent 的全部写入（#顺手）。
// 返回写错误：对端已死（半开/消失）时写会失败，调用方据此主动关闭连接，唤醒 ReadMessage 触发清理，杜绝 goroutine 泄漏。
func (c *Client) safePing() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
	defer c.conn.SetWriteDeadline(time.Time{})
	return c.conn.WriteMessage(websocket.PingMessage, nil)
}

// viewerWriteTimeout 单帧写出超时。压缩后的全量快照约 285KB，30 秒还写不完
// 说明这个 viewer 已经彻底跟不上（断网、链路极慢或标签页被冻结）。
// 此时直接断开让它按前端的重连逻辑重来，好过让 writePump 永久阻塞在一次写上——
// 阻塞期间 drop-oldest 换不动队列，界面只会停在越来越旧的快照上。
const viewerWriteTimeout = 30 * time.Second

// agentWriteTimeout 单帧（Ping / 控制指令）写出超时。对端若不读，最多阻塞该时长后失败并立即
// 释放 writeMu，避免永久卡死该 agent 连接上的所有 Web SSH / 部署写入（#顺手：safePing 无写超时）。
// 每次写前设置、写后用零值清除，确保不影响同连接上其他写入（如终端指令 safeWrite）。
const agentWriteTimeout = 10 * time.Second

// writePump 持续把 send 通道的消息写出到连接。
// 目前只有 viewer 连接使用（agent 与终端方向走带锁的 safeWrite 直写），
// 因此这里设置写超时不会影响 agent 连接上的终端指令下发。
// 写失败时关闭连接，让 handler 侧阻塞中的 ReadMessage 立即返回并注销该 viewer。
func (c *Client) writePump() {
	defer c.conn.Close()
	for msg := range c.send {
		if err := c.conn.SetWriteDeadline(time.Now().Add(viewerWriteTimeout)); err != nil {
			return
		}
		if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
			return
		}
	}
}

// closeSend 幂等地关闭 send 通道。必须在 removeViewer 之后调用：
// 此时本 viewer 已从 h.viewers 移除，BroadcastToViewers 不会再 select 到该通道，
// 关闭不会触发「向已关通道发送」的 panic，writePump 随即退出（#6）。
func (c *Client) closeSend() {
	c.closeOnce.Do(func() {
		close(c.send)
	})
}
