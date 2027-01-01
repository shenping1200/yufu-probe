package main

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"
)

//go:embed static
var staticFS embed.FS

// Windows 客户端自托管脚本与二进制：由服务端自身下发，任意新 VPS 无需 CF 隧道也能用。
// .txt 由本服务以 text/plain; charset=utf-8 提供，避免 Windows PowerShell 5.1
// 把 application/x-powershell 的 .Content 解析成 byte[] 导致 "iwr | iex" 崩掉。
//
//go:embed dl
var dlFS embed.FS

//go:embed dl/yufu-agent-windows-amd64.exe
var winAgentExe []byte

var staticSubFS fs.FS

func init() {
	sub, err := fs.Sub(staticFS, "static")
	if err == nil {
		staticSubFS = sub
	}
}

var upgrader = websocket.Upgrader{
	CheckOrigin: nil, // 默认同源校验：跨站 WebSocket 直接拒绝；空 Origin(agent/服务端)放行
}

// viewerUpgrader 专供浏览器 viewer 连接，比 upgrader 多开了 permessage-deflate 压缩。
//
// 为什么必须压缩：全量快照的体积与机器数成正比，2500 台时单帧约 1.6MB，
// 每秒一帧就是 12.8 Mbps 的持续下行。浏览器吃不下，帧就会堆在 viewer 的发送队列里，
// 于是管理员改完分组后，界面要先把队列中「改动之前」的陈旧快照逐帧消费完才会更新——
// 表现就是机器改完分组先消失、几秒后跳回原组、再过十几秒才真正过去。
// deflate 对这种高度重复的 JSON 压缩率极高：拿线上 2583 台的真实快照实测，
// 1.6MB 压到 284KB（压掉 82%，level 1 仅耗时 9ms），是消除回跳的关键。
//
// 为什么只给 viewer 开：agent 连接数量以千计，逐连接的压缩上下文会显著抬高内存，
// 而上报报文只有几百字节、压缩收益微乎其微。所以 agent 与终端继续用不压缩的 upgrader。
var viewerUpgrader = websocket.Upgrader{
	CheckOrigin:       func(r *http.Request) bool { return true },
	EnableCompression: true,
}

// 源码仓库全名（用于生成安装命令的下载链接），与 install-agent.sh 默认仓库保持一致
const repoOwner = "shenping1200"
const repoName = "yufu-probe"

func repoFullName() string { return repoOwner + "/" + repoName }

// AgentReport 客户端上报的数据结构
type AgentReport struct {
	UUID      string  `json:"uuid"`
	Hostname  string  `json:"hostname"`
	IP        string  `json:"ip"`
	PublicIP  string  `json:"public_ip"`
	PublicIP4 string  `json:"public_ip4"`
	PublicIP6 string  `json:"public_ip6"`
	OS        string  `json:"os"`
	Platform  string  `json:"platform"`
	BootTime  int64   `json:"boot_time"`
	Uptime    int64   `json:"uptime"`
	CPU       float64 `json:"cpu"`
	CPUCount  int     `json:"cpu_count"`
	MemUsed   float64 `json:"mem_used"`
	MemTotal  float64 `json:"mem_total"`
	DiskUsed  float64 `json:"disk_used"`
	DiskTotal float64 `json:"disk_total"`
	RxRate    float64 `json:"rx_rate"`
	TxRate    float64 `json:"tx_rate"`
	RxDelta   float64 `json:"rx_delta"`
	TxDelta   float64 `json:"tx_delta"`
}

// reportEnvelope 是 agent 上报报文的统一解析结构，用于「一次解析、按 action 分派」。
//
// 嵌入 AgentReport 后，它的字段（uuid / hostname / cpu / ...）在 encoding/json 眼里
// 会被当作本结构的平级字段处理，因此一条报文只需一次 Unmarshal 就能同时拿到
// action 与全部业务字段，无需像旧实现那样把同一段 JSON 反复解析三遍。
type reportEnvelope struct {
	Action  string `json:"action"`
	Session string `json:"session"`
	Data    string `json:"data"`
	AgentReport
}

// broadcastAgents 把当前内存中的全量状态推送给所有 viewer。
// 由 main.go 的定时 ticker 周期调用（不再在每条上报里调用），
// 因此广播频率固定为 1 次/秒，与客户端数量解耦。
// 同时携带当前「分组名注册表」，使前端能正确渲染「+ 新建分组」等空分组。
// broadcastSeq 是每次向 viewer 广播全量快照时自增的序列号。
// 前端据此丢弃过期/重复帧：只有 seq 严格大于已应用 seq 的帧才会覆盖本地状态，
// 这样即便后端发送缓冲积压先推来了改动前的旧快照，也不会把前端的乐观更新打回原状。
var broadcastSeq uint64

// broadcastAgentsFull 推送【全量快照】给所有 viewer。
//
// 用于三种场景：viewer 刚连上的首帧、每 60 秒一次的对账帧、以及管理员操作后的即时推送。
// 成本与机器总数成正比（5000 台约 3.7MB），因此**不能**每秒调用——日常刷新走
// broadcastAgentsDelta。全量帧的另一个职责是"纠偏"：增量广播万一丢帧或乱序，
// 下一帧全量会把前端状态重新对齐，保证显示永远不会与后端长期不一致。
func broadcastAgentsFull(hub *Hub) {
	// 广播门控（P0 性能修复）：无人观看实时面板时，直接跳过全量快照拷贝+序列化。
	// 即便 agent 上报/离线等事件触发本函数，只要当前没有 viewer 连接就无需序列化——
	// 把"每秒约 1MB 快照"的 CPU 开销彻底降到零（挖矿部署等后台任务不受影响）。
	// 注意：viewerWSHandler 在 addViewer 之后才调用本函数，故新连接的浏览器仍能拿到首帧快照。
	if !hub.HasViewers() {
		return
	}
	list := live.Snapshot()
	groups := live.Groups()
	seq := atomic.AddUint64(&broadcastSeq, 1)
	payload, err := json.Marshal(map[string]interface{}{"type": "agents", "data": list, "groups": groups, "seq": seq})
	if err != nil {
		return
	}
	// 全量帧已包含截至此刻的完整状态，丢弃此前积压的增量，避免下一帧重复推送同样的变化。
	live.MarkBroadcasted()
	hub.BroadcastToViewers(payload)
}

// broadcastAgentsDelta 推送【增量】给所有 viewer：只包含自上次广播以来真正变化的机器。
//
// 为什么必须有它：全量快照体积 = 机器数 × 每台约 750 字节。2138 台实测 1.6MB/帧，
// 每秒一帧意味着服务端每秒要序列化+压缩 1.6MB、浏览器每秒要 JSON.parse 1.6MB。
// 到了 5000 台就是 3.7MB/秒——服务端单核扛不住，浏览器主线程也会被解析和 GC 堵死，
// 表现为"点一下按钮要顿半秒"。而实际上每秒真正变化的通常只有几十台（心跳是错峰的），
// 增量帧能把单帧从 MB 级降到 KB 级，服务端和浏览器同时减负。
//
// 安全性：增量只推"变化的部分"，所以删除必须单独下发（removed），否则被删的机器
// 会永远残留在面板上；序号 seq 与全量帧共用同一个计数器，前端据此丢弃过期帧。
func broadcastAgentsDelta(hub *Hub) {
	if !hub.HasViewers() {
		// 无人观看时直接丢弃待广播的增量：不积压，也不会漏——
		// 下次有 viewer 连上时会先收到一帧全量快照（见 viewerWSHandler）。
		live.MarkBroadcasted()
		return
	}
	changed, removed := live.TakeDelta()
	if len(changed) == 0 && len(removed) == 0 {
		return
	}
	groups := live.Groups()
	seq := atomic.AddUint64(&broadcastSeq, 1)
	payload, err := json.Marshal(map[string]interface{}{
		"type":    "agents_delta",
		"changed": changed,
		"removed": removed,
		"groups":  groups,
		"seq":     seq,
	})
	if err != nil {
		return
	}
	hub.BroadcastToViewers(payload)
}

// broadcastAgents 是对外统一的"状态变了，推给面板"入口。
// 管理员改动（改分组/改别名/删机器等）是低频且要求立刻生效的，直接推全量最稳妥：
// 一次操作只多花一帧的代价，却顺带完成一次对账，避免增量丢帧让操作看起来"没生效"。
func broadcastAgents(hub *Hub) {
	broadcastAgentsFull(hub)
}

// isSecureCookie 判断 session cookie 是否标记 Secure：HTTPS 直连或经反代以 https 回源时为真，
// 避免明文 HTTP 下令牌被窃听（#10）。
func isSecureCookie(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return r.Header.Get("X-Forwarded-Proto") == "https"
}

// clientIP 提取请求来源 IP。仅当「直连来源 IP」落在可信反代列表 trusted 内时，才信任
// clientIP 返回用于审计/限流的客户端来源 IP。
//
// 信任策略（见 v3 复审 🔴 P1 与 v5 复审 🟠 V4-1）：
//   - 显式配置 trusted_proxy 时，仅当直连来源落在该列表内才信任 X-Forwarded-For；
//   - 未配置 trusted_proxy 时，若直连来源是私网/回环（几乎必然是本机或同网络的反代），自动信任 XFF；
//   - 公网直连暴露（直连来源是公网 IP）时仍只用 RemoteAddr，保留「不信任伪造 XFF」的安全意图
//     （公网攻击者无法伪造私网/回环来源 IP，BCP38 入口过滤会丢弃）。
//
// V4-1 修复：信任 XFF 时取【最右（最后追加）且合法 IP】的一项，而非最左——
// 最左可被客户端伪造，导致伪造 XFF 无限换限流桶绕过登录限流（限流是 bcrypt 的前提，前提没补上
// bcrypt 的 70ms 成本会变成 CPU DoS 杠杆）；最右项是可信反代基于真实连接刚写上的真实客户端，
// 既正确分桶又不可伪造。同时校验为合法 IP，避免垃圾值进入日志/限流桶（日志注入）。
func clientIP(r *http.Request, trusted []*net.IPNet) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}

	// 是否应当信任 X-Forwarded-For（见 v3 复审 🔴 P1、v5 复审 🟠 V4-1、v6 复审 🟠 V4-2）：
	//  - 直连来源是私网/回环（反代几乎必然，且公网攻击者无法伪造私网/回环来源，BCP38 入口过滤会丢弃）→ 始终信任 XFF；
	//  - 或显式配置 trusted_proxy 且直连来源落在该列表内（公网反代/CDN 场景）；
	// 直连来源是公网 IP 时不信任 XFF（避免外部客户端伪造 XFF 无限换桶绕过登录限流），退回 RemoteAddr。
	// V4-2 修复：显式配置了 trusted_proxy 但直连来源（私网/回环反代）没在列表内时，旧逻辑回落 RemoteAddr
	// 导致所有请求共用一个限流桶（self-DoS）；改为私网/回环来源恒信任 XFF，既修 self-DoS 又保留安全意图。
	srcIP := net.ParseIP(host)
	sourcePrivate := srcIP != nil && (srcIP.IsLoopback() || srcIP.IsPrivate())
	trustXFF := sourcePrivate || (len(trusted) > 0 && isTrustedProxy(host, trusted))

	if trustXFF {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if ip := rightmostValidXFF(xff, trusted); ip != "" {
				if len(trusted) == 0 {
					proxyAutoTrustLogged.Do(func() {
						log.Printf("[config] 检测到反代（私网/回环来源），已自动信任 X-Forwarded-For 取真实客户端 IP（取最右合法项）；如需收紧可显式配置 trusted_proxy")
					})
				}
				return ip
			}
		}
		return host
	}

	// 显式配置了 trusted_proxy，但直连来源是私网/回环且不在列表内：已按「私网/回环恒信任 XFF」
	// 自动信任（与未配置 trusted_proxy 时一致），不会 self-DoS；但若要收紧只信任列表内反代，
	// 应把该来源加入 trusted_proxy。提示运维核对配置。
	if len(trusted) > 0 {
		if srcIP != nil && (srcIP.IsLoopback() || srcIP.IsPrivate()) && !isTrustedProxy(host, trusted) {
			proxyTrustMismatchLogged.Do(func() {
				log.Printf("[WARN] trusted_proxy 已配置，但直连来源 %s 是私网/回环且不在列表内；已按私网/回环自动信任 X-Forwarded-For（与未配置时一致，不会 self-DoS）。如需收紧只信任列表内反代，请把它加入 trusted_proxy", host)
			})
		}
	}
	return host
}

// rightmostValidXFF 从 X-Forwarded-For 取【最右（最后追加）且为合法 IP】的项。
// 最左项可被客户端伪造（绕过限流），最右项才是可信反代基于真实连接刚写上的；自右向左扫描，
// 遇到第一个合法 IP 即返回；若最右项是垃圾/伪造（非法 IP）则继续向左找，全部非法返回空串
// （调用方回退 RemoteAddr）。（V4-1）
// V6-2：显式配置 trusted_proxy 时，跳过落在可信网段内的项（多层反代时最右项可能就是反代自身的
// 内网 IP，跳过它才能取到真实客户端 IP）。
// V7-1：未配置 trusted_proxy 时，反代自身回源地址几乎必然为私网/回环，故对私网/回环项同样跳过
// （两层及以上反代且未配置 trusted_proxy 时，否则会取到反代自身内网 IP 并触发 self-DoS 变体）。
// 全部被跳过（例如 XFF 里全是私网/回环）时返回空串，调用方回落 RemoteAddr，不取伪造值。
// V6-3：返回 net.ParseIP(cand).String() 规范化，避免 ::ffff:1.2.3.4 与 1.2.3.4、IPv6 不同写法
// 被拆成多个限流桶。
func rightmostValidXFF(xff string, trusted []*net.IPNet) string {
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(parts[i])
		if cand == "" {
			continue
		}
		ip := net.ParseIP(cand)
		if ip == nil {
			// 最右项非法（垃圾/伪造），继续向左找
			continue
		}
		// 跳过可信反代自身 IP（多层反代场景）
		if len(trusted) > 0 {
			if isTrustedProxy(cand, trusted) {
				continue
			}
		} else if ip.IsLoopback() || ip.IsPrivate() {
			// 未配置 trusted_proxy 时，反代自身回源地址几乎必然是私网/回环，
			// 据此启发式跳过，避免两层及以上反代时取到反代自身内网 IP（V7-1）。
			continue
		}
		return ip.String()
	}
	return ""
}

// proxyAutoTrustLogged 保证反代自动信任 XFF 的提示只打印一次，避免刷屏。
var proxyAutoTrustLogged sync.Once

// proxyTrustMismatchLogged 保证 trusted_proxy 配置不匹配的告警只打印一次。
var proxyTrustMismatchLogged sync.Once

// isTrustedProxy 判断直连来源 IP 是否落在可信反代网段内。
func isTrustedProxy(host string, nets []*net.IPNet) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ---------- 登录限流（按来源 IP） ----------
// 连续 loginMaxFail 次失败锁定 loginLockSecs 秒，直接掐断对管理员口令的无限爆破。
type loginLimitEntry struct {
	fail        int
	lockedUntil int64
	last        int64 // 最近一次失败时间（Unix 秒），用于 TTL 清理，避免失败 IP 永久残留
}

var (
	loginMu    sync.Mutex
	loginFails = make(map[string]*loginLimitEntry)
)

const (
	loginMaxFail  = 5
	loginLockSecs = 15 * 60
	loginFailTTL  = 30 * 60 // 失败记录最多保留 30 分钟，过期即视为无记录（#顺手：loginFails 无界增长）
)

func loginCheck(ip string) (locked bool, remain int64) {
	loginMu.Lock()
	defer loginMu.Unlock()
	e, ok := loginFails[ip]
	if !ok {
		return false, 0
	}
	now := time.Now().Unix()
	if now-e.last > loginFailTTL {
		delete(loginFails, ip)
		return false, 0
	}
	if e.lockedUntil > now {
		return true, e.lockedUntil - now
	}
	return false, 0
}

func loginRegisterFailure(ip string) (locked bool, remain int64) {
	loginMu.Lock()
	defer loginMu.Unlock()
	now := time.Now().Unix()
	e := loginFails[ip]
	if e == nil {
		e = &loginLimitEntry{}
		loginFails[ip] = e
	} else if now-e.last > loginFailTTL {
		// 记录已过期，重置计数（避免永久累积、绕过限流语义失真）
		e.fail = 0
		e.lockedUntil = 0
	}
	e.last = now
	e.fail++
	if e.fail >= loginMaxFail {
		e.lockedUntil = now + loginLockSecs
		return true, loginLockSecs
	}
	return false, 0
}

func loginReset(ip string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	delete(loginFails, ip)
}

// startLoginFailsReaper 周期性清理过期的登录失败记录，避免一次性扫描 IP（每个 IP 只试一次）
// 永不回访导致条目永久残留、map 缓慢增长（v3 🟡：loginCheck/RegisterFailure 的 TTL 清理是
// 惰性的，只在命中该 IP 时才触发；这里补一个主动周期清理兜底）。
func startLoginFailsReaper() {
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for range t.C {
			now := time.Now().Unix()
			loginMu.Lock()
			for ip, e := range loginFails {
				if now-e.last > loginFailTTL {
					delete(loginFails, ip)
				}
			}
			loginMu.Unlock()
		}
	}()
}

func loginHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r, cfg.trustedNets)
		if locked, remain := loginCheck(ip); locked {
			http.Error(w, fmt.Sprintf("尝试过于频繁，请 %d 秒后重试", remain), http.StatusTooManyRequests)
			return
		}
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		userOK := subtle.ConstantTimeCompare([]byte(req.Username), []byte(cfg.Admin.Username)) == 1
		passOK := checkAdminPassword(req.Password, cfg.Admin.Password)
		if !userOK || !passOK {
			locked, remain := loginRegisterFailure(ip)
			if locked {
				log.Printf("[audit] 登录失败过多，已锁定来源 %s %d 秒", ip, remain)
				http.Error(w, fmt.Sprintf("错误次数过多，已锁定 %d 秒", remain), http.StatusTooManyRequests)
			} else {
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
			}
			return
		}
		loginReset(ip)
		token, err := createSession(db, roleAdmin)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookie,
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			Secure:   isSecureCookie(r),
			SameSite: http.SameSiteLaxMode,
		})
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

// isBcryptHash 判断存储的口令是否为 bcrypt 哈希（以 $2a$ / $2b$ / $2y$ 开头）。
// bcrypt 哈希自带算法/版本/成本/盐，无需额外字段标记。
func isBcryptHash(s string) bool {
	return strings.HasPrefix(s, "$2a$") || strings.HasPrefix(s, "$2b$") || strings.HasPrefix(s, "$2y$")
}

// checkAdminPassword 兼容比对：存储值为 bcrypt 哈希时走 bcrypt 常数时间比对；
// 否则走原 subtle.ConstantTimeCompare 明文比较（向后兼容未迁移的旧部署）。
// 这样老部署（明文 admin.password）无需停机即可继续登录，运维随后把口令替换成
// `yufu-server hash-password <口令>` 生成的哈希即可无缝切换到哈希校验（见 main.go）。
func checkAdminPassword(submitted, stored string) bool {
	if isBcryptHash(stored) {
		return bcrypt.CompareHashAndPassword([]byte(stored), []byte(submitted)) == nil
	}
	return subtle.ConstantTimeCompare([]byte(submitted), []byte(stored)) == 1
}

func logoutHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(sessionCookie); err == nil {
			deleteSession(db, c.Value)
		}
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookie,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   isSecureCookie(r),
			MaxAge:   -1,
		})
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

func meHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		role := roleVisitor
		if c, err := r.Cookie(sessionCookie); err == nil && sessionRole(db, c.Value) == roleAdmin {
			role = roleAdmin
		}
		json.NewEncoder(w).Encode(map[string]string{
			"username": cfg.Admin.Username,
			"role":     role,
		})
	}
}

// installCommandHandler 返回给新 VPS 用的客户端一键安装命令。
// 服务端地址取自请求 Host（与浏览器访问面板的地址一致，兼容公网域名/反代场景）；
// Token 为服务端配置的 agent_token。
func installCommandHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 推导 ws/wss 协议
		scheme := "ws"
		if r.TLS != nil {
			scheme = "wss"
		}
		if fp := r.Header.Get("X-Forwarded-Proto"); fp == "https" {
			scheme = "wss"
		} else if fp == "http" {
			scheme = "ws"
		}
		host := r.Host
		if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
			host = fh
		}
		wsURL := scheme + "://" + host
		command := "bash <(curl -sSL https://raw.githubusercontent.com/" + repoFullName() + "/main/install-agent.sh) " + wsURL + " " + cfg.AgentToken
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"command": command,
			"ws":      wsURL,
			"token":   cfg.AgentToken,
		})
	}
}

// requestHTTPBase 由请求推导出面板的 http(s) 根地址（兼容公网域名/反代），
// 供 Windows 卸载脚本回调 DELETE /api/agents/{uuid} 使用。
func requestHTTPBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if fp := r.Header.Get("X-Forwarded-Proto"); fp == "https" {
		scheme = "https"
	} else if fp == "http" {
		scheme = "http"
	}
	host := r.Host
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
		host = fh
	}
	return scheme + "://" + host
}

// requestWSBase 由请求推导出 agent 应连接的 WebSocket 根地址：
//   - 经 HTTPS 反代/CF 隧道访问面板 → wss://<同主机>（443）；
//   - 直连 HTTP 访问面板 → ws://<主机>:<cfg.Port>（URL 已带端口则沿用）。
//
// 这样同一套生产命令在「有 CF 隧道」和「普通 VPS 直连」下都自动生效。
func requestWSBase(r *http.Request, cfg *Config) string {
	base := requestHTTPBase(r)
	if strings.HasPrefix(base, "https://") {
		return "wss://" + strings.TrimPrefix(base, "https://")
	}
	host := strings.TrimPrefix(base, "http://")
	if !strings.Contains(host, ":") {
		port := cfg.Port
		if port == 0 {
			port = 19527
		}
		host = fmt.Sprintf("%s:%d", host, port)
	}
	return "ws://" + host
}

// installCommandWinHandler 返回生产 Windows 客户端一键安装命令（通用化）。
// 脚本与二进制均由当前面板服务自托管在 /dl/；连接地址由访问面板的地址推导，
// 经 CF 隧道时自动 wss + 隧道下载，直连 VPS 时自动 ws://ip:19527 + 直连下载。
func installCommandWinHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiBase := requestHTTPBase(r)
		dlBase := apiBase + "/dl"
		ws := requestWSBase(r, cfg)
		command := `$env:YUFU_SERVER="` + ws + `"; $env:YUFU_DL_BASE="` + dlBase + `"; $env:YUFU_TOKEN="` + cfg.AgentToken + `"; iwr -useb ` + dlBase + `/install-agent.txt | iex`
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"command": command,
			"ws":      ws,
			"dl":      dlBase,
			"token":   cfg.AgentToken,
		})
	}
}

// uninstallCommandWinHandler 返回生产 Windows 客户端一键卸载命令（通用化）。
// 卸载脚本读取本机 UUID，携带 Agent Token 调用面板 DELETE /api/agents/{uuid}
// 注销记录，再停删 YuFuProbe 服务并清理 %ProgramData%\YuFuProbe。
func uninstallCommandWinHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiBase := requestHTTPBase(r)
		command := `$env:YUFU_API_BASE="` + apiBase + `"; $env:YUFU_TOKEN="` + cfg.AgentToken + `"; iwr -useb ` + apiBase + `/dl/uninstall-agent.txt | iex`
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"command": command,
			"api":     apiBase,
			"token":   cfg.AgentToken,
		})
	}
}

// downloadHandler 下发 Windows 客户端脚本与二进制（全部内嵌）。
// .txt 强制 text/plain; charset=utf-8，规避 PowerShell 5.1 iwr | iex 的 byte[] 坑。
func downloadHandler(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/dl/")
	if name == "" || strings.Contains(name, "..") || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if name == "yufu-agent-windows-amd64.exe" {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(winAgentExe)))
		_, _ = w.Write(winAgentExe)
		return
	}
	data, err := dlFS.ReadFile("dl/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(name, ".txt") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else if strings.HasSuffix(name, ".ps1") {
		w.Header().Set("Content-Type", "application/x-powershell; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	_, _ = w.Write(data)
}

func agentsHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list := live.Snapshot()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(list)
	}
}

func aliasHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uuid := mux.Vars(r)["uuid"]
		var req struct {
			Alias string `json:"alias"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := SetAlias(db, uuid, req.Alias); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

func trafficHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uuid := mux.Vars(r)["uuid"]
		list, err := GetTrafficHistory(db, uuid)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(list)
	}
}

// updateAgentHandler 更新机器的显示名称、备注与到期时间（管理员鉴权）
func updateAgentHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uuid := mux.Vars(r)["uuid"]
		// 兼容两种请求体：{name, remark, expire_at} 或 {alias, remark, expire_at}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// 指针语义：nil = 未提供（保持不变）；非 nil = 显式设置（含空串清空）
		var alias *string
		if v, ok := raw["name"]; ok {
			var s string
			_ = json.Unmarshal(v, &s)
			alias = &s
		} else if v, ok := raw["alias"]; ok {
			var s string
			_ = json.Unmarshal(v, &s)
			alias = &s
		}
		var remark *string
		if v, ok := raw["remark"]; ok {
			var s string
			_ = json.Unmarshal(v, &s)
			remark = &s
		}
		var group *string
		groupProvided := false
		if v, ok := raw["group"]; ok {
			var s string
			_ = json.Unmarshal(v, &s)
			group = &s
			groupProvided = true
		}
		var expireAt *int64
		if v, ok := raw["expire_at"]; ok {
			if string(v) == "null" {
				z := int64(0)
				expireAt = &z // 显式清空到期时间
			} else if len(v) > 0 {
				var n int64
				if err := json.Unmarshal(v, &n); err == nil {
					expireAt = &n
				}
			}
		}
		if err := UpdateAgent(db, uuid, alias, remark, group, expireAt); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		live.UpdateAdmin(uuid, alias, remark, group, expireAt)
		// 保持内存态「分组名注册表」与 DB 一致
		if group != nil && *group != "" {
			live.AddGroup(*group)
		}
		// 管理员改分组即重新武装自动部署：清空 done/failed 终态，
		// 使本机进入源分组后能被规则重新部署（见 resetDeployState）。
		if groupProvided {
			if err := resetDeployState(db, uuid); err != nil {
				log.Printf("[api] 清空 %s deploy_state 失败: %v", uuid, err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

// 离线分组是前端虚拟分组，不对应任何真实 group_name，禁止当作真实分组增删改
const reservedOfflineGroup = "⚠ 离线"

// renameGroupHandler 重命名分组：把所有 group_name=oldName 的客户端改成新名字
func renameGroupHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		oldName := mux.Vars(r)["name"]
		if oldName == "" || oldName == reservedOfflineGroup {
			http.Error(w, "invalid group", http.StatusBadRequest)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		newName := strings.TrimSpace(req.Name)
		if newName == "" || newName == reservedOfflineGroup || strings.ContainsAny(newName, "/\\") {
			http.Error(w, "invalid new name", http.StatusBadRequest)
			return
		}
		n, err := RenameGroup(db, oldName, newName)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		live.RenameGroup(oldName, newName)
		broadcastAgents(hub)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "affected": n, "old": oldName, "new": newName})
	}
}

// deleteGroupHandler 删除分组：把该分组下所有客户端移回「未分组」（group_name 置空）
func deleteGroupHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := mux.Vars(r)["name"]
		if name == "" || name == reservedOfflineGroup {
			http.Error(w, "invalid group", http.StatusBadRequest)
			return
		}
		n, err := DeleteGroup(db, name)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		live.DeleteGroup(name)
		broadcastAgents(hub)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "affected": n, "name": name})
	}
}

// 校验分组名合法性：禁止空、保留名、含 / \
func isValidGroupName(name string) bool {
	if name == "" || name == reservedOfflineGroup || name == "未分组" {
		return false
	}
	if strings.ContainsAny(name, "/\\") {
		return false
	}
	return true
}

// createGroupHandler 新建分组（不要求任何客户端属于此分组，可建一个空组供后续使用）
func createGroupHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(req.Name)
		if !isValidGroupName(name) {
			http.Error(w, "invalid group name", http.StatusBadRequest)
			return
		}
		if err := AddGroup(db, name); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		live.AddGroup(name)
		broadcastAgents(hub)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "name": name})
	}
}

// listGroupsHandler 返回当前所有已注册分组名（用于编辑机器的下拉框）
func listGroupsHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 优先使用内存态（包含本进程内新建的组，与 WS 广播一致）
		gs := live.Groups()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(gs)
	}
}

// groupSortAllHandler 返回所有分组的排序偏好（GET，登录即可读）
func groupSortAllHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m, err := GetAllGroupSort(db)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(m)
	}
}

// groupSortSaveHandler 保存某分组的排序偏好（POST，仅管理员）
// body: {"group":"", "mode":"default|uptime_asc|uptime_desc|custom", "order":["uuid",...]}
func groupSortSaveHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Group string   `json:"group"`
			Mode  string   `json:"mode"`
			Order []string `json:"order"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.Order == nil {
			req.Order = []string{}
		}
		if err := SetGroupSort(db, req.Group, req.Mode, req.Order); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

// requireAgentToken 校验 Agent Token（兼容 Authorization: Bearer <token> 或 ?token= 查询参数）
func requireAgentToken(cfg *Config, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("Authorization")
		tok = strings.TrimPrefix(tok, "Bearer ")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok != cfg.AgentToken {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// requireAgentTokenOrAdmin 允许「Agent Token」或「管理员会话」任一种身份调用。
// 用于删除接口：uninstall-agent.sh（带 Agent Token 自卸载）与管理员面板共用同一 DELETE 入口，
// 不需要为面板再开一条独立路由。
func requireAgentTokenOrAdmin(cfg *Config, db *sql.DB, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 1) 管理员会话优先
		if c, err := r.Cookie(sessionCookie); err == nil {
			if sessionRole(db, c.Value) == roleAdmin {
				next(w, r)
				return
			}
		}
		// 2) 退而求其次：Agent Token（uninstall-agent.sh 用）
		tok := r.Header.Get("Authorization")
		tok = strings.TrimPrefix(tok, "Bearer ")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok != "" && tok == cfg.AgentToken {
			next(w, r)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	}
}

// deleteAgentHandler 删除机器（agent 主动注销或管理员移除，需 Agent Token 鉴权）
func deleteAgentHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uuid := mux.Vars(r)["uuid"]
		if err := DeleteAgent(db, uuid); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		live.Remove(uuid)
		broadcastAgents(hub)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

// batchDeleteAgentsHandler 批量删除机器（管理员）。body: {"uuids":[...]}
func batchDeleteAgentsHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UUIDs []string `json:"uuids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.UUIDs) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, uuid := range req.UUIDs {
			_ = DeleteAgent(db, uuid)
			live.Remove(uuid)
		}
		broadcastAgents(hub)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "deleted": len(req.UUIDs)})
	}
}

// batchUpdateAgentsHandler 批量更新选中机器的分组/备注/到期（管理员）。
// 只改请求中出现的字段，未出现的字段保持原值（避免清空）。
// body: {"uuids":[...], "group":可选, "remark":可选, "expire_at":可选}
func batchUpdateAgentsHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UUIDs    []string `json:"uuids"`
			Group    *string  `json:"group"`
			Remark   *string  `json:"remark"`
			ExpireAt *int64   `json:"expire_at"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.UUIDs) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, uuid := range req.UUIDs {
			if req.Group != nil {
				if err := SetAgentGroup(db, uuid, *req.Group); err != nil {
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
				live.PatchAgentFields(uuid, req.Group, nil, nil)
				if *req.Group != "" {
					live.AddGroup(*req.Group)
				}
				// 管理员改分组即重新武装自动部署：清空 done/failed 终态，
				// 使本机进入源分组后能被规则重新部署（见 resetDeployState）。
				if err := resetDeployState(db, uuid); err != nil {
					log.Printf("[api] 清空 %s deploy_state 失败: %v", uuid, err)
				}
			}
			if req.Remark != nil {
				if err := SetAgentRemark(db, uuid, *req.Remark); err != nil {
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
				live.PatchAgentFields(uuid, nil, req.Remark, nil)
			}
			if req.ExpireAt != nil {
				if err := SetAgentExpire(db, uuid, req.ExpireAt); err != nil {
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
				live.PatchAgentFields(uuid, nil, nil, req.ExpireAt)
			}
		}
		broadcastAgents(hub)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "updated": len(req.UUIDs)})
	}
}

// uninstallCommandHandler 返回在客户端执行即可卸载 Agent 的命令（管理员）。
// 与 installCommandHandler 镜像，只把脚本换成 uninstall-agent.sh。
// 卸载脚本会自动探测本机 UUID 并调用 DELETE /api/agents/{uuid}（带 Agent Token）。
func uninstallCommandHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme := "ws"
		if r.TLS != nil {
			scheme = "wss"
		}
		if fp := r.Header.Get("X-Forwarded-Proto"); fp == "https" {
			scheme = "wss"
		} else if fp == "http" {
			scheme = "ws"
		}
		host := r.Host
		if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
			host = fh
		}
		wsURL := scheme + "://" + host
		command := "bash <(curl -sSL https://raw.githubusercontent.com/" + repoFullName() + "/main/uninstall-agent.sh) " + wsURL + " " + cfg.AgentToken
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"command": command,
			"ws":      wsURL,
			"token":   cfg.AgentToken,
		})
	}
}

// agent 连接保活参数：服务端每 agentPingPeriod 发一次 ping，agent 自动回 pong；
// 读超时设为 agentPongPeriod，pong 到达即刷新。超过即判定 agent 死连接（#7）。
const (
	agentPingPeriod = 50 * time.Second
	agentPongWait   = 60 * time.Second
)

// agentWSHandler 接收客户端上报（需 Token）
func agentWSHandler(cfg *Config, db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != cfg.AgentToken {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		// 读超时 + ping/pong：检测 agent 掉电/断网（无 FIN/RST）导致的半开连接，
		// 否则 hub.findAgent 仍返回死连接，Web SSH/部署会干等到写超时才失败（#7）。
		conn.SetReadDeadline(time.Now().Add(agentPongWait))
		conn.SetPongHandler(func(string) error {
			conn.SetReadDeadline(time.Now().Add(agentPongWait))
			return nil
		})
		// agent 连接也需要一个 Client 句柄（终端网关靠它 safeWrite 下发 shell 指令）。
		// 这里不跑 writePump：agent 方向走带锁的 safeWrite 直写，不用 send 通道。
		client := &Client{hub: hub, conn: conn, send: make(chan []byte, 8), role: "agent"}
		client.lastRead.Store(time.Now().UnixNano()) // 看门狗基准：连接建立即开始计时
		// ping 保活协程：用 pingDone channel 显式控制退出（#N2）。
		// time.Ticker.Stop() 不会关闭 channel，若只依赖 Stop，handler 返回后 goroutine 会永久卡在
		// range 上退不出来——每次 agent 断开都泄漏一个 goroutine（规模 2500 台时尤为严重）。
		// 关键：close(pingDone) 必须排在 conn.Close() 之前（见下方 defer 函数），
		// 否则 goroutine 可能在 conn 关闭后又往已关闭连接写一次 Ping。
		pingDone := make(chan struct{})
		go func() {
			t := time.NewTicker(agentPingPeriod)
			defer t.Stop()
			for {
				select {
				case <-pingDone:
					return
				case <-t.C:
					if err := client.safePing(); err != nil {
						// 写失败说明连接已死（半开/对端消失）：主动关闭，唤醒 ReadMessage
						// 使其返回错误 → handler 退出 → defer 清理 pingDone/removeAgent/conn，避免协程泄漏。
						client.conn.Close()
						return
					}
					// 看门狗：连接长时间无任何读活动（对端消失但写缓冲仍接受、safePing 不报错），主动关闭回收。
					// 阈值取 2×agentPongWait，给正常空闲 agent 留足余量。
					if last := client.lastRead.Load(); last != 0 && time.Since(time.Unix(0, last)) > 2*agentPongWait {
						client.conn.Close()
						return
					}
				}
			}
		}()
		var agentUUID string
		defer func() {
			close(pingDone) // 先让 ping 保活协程退出，再关连接
			if agentUUID != "" {
				// 只有当前登记的连接才是真正的断线者：旧连接被新连接替换后退出时，
				// 不得关闭新连接名下的 Web SSH/批量命令会话，也不得删除新连接的登记。
				if hub.removeAgent(agentUUID, client) {
					notifyAgentGone(agentUUID)   // 关闭该 agent 名下所有 Web SSH 会话
					abortExecForAgent(agentUUID) // 中止该 agent 名下所有批量命令会话，别让调用方干等到超时
				}
			}
			conn.Close()
		}()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			client.lastRead.Store(time.Now().UnixNano()) // 更新最后读时间，看门狗据此判断连接是否仍存活
			// 一次解析，按 action 分派（性能修复 P4）。
			//
			// 旧实现是「先试着解析成控制消息 → 再试着解析成终端消息 → 最后解析成状态上报」，
			// 等于把同一段 JSON 完整解析了三遍。2000+ 台机器每秒数百条上报时，其中两遍是
			// 纯浪费的 CPU，还会产生三倍临时对象加重 GC；到 5000 台规模这笔开销相当可观。
			//
			// 现在把三类消息的字段收进同一个结构体（嵌入 AgentReport 复用其字段定义），
			// 只解析一次就能同时拿到 action 与全部业务字段，再按 action 走不同分支。
			var env reportEnvelope
			if err := json.Unmarshal(data, &env); err != nil {
				continue
			}

			// 1) 控制消息：客户端主动注销（收到 SIGTERM 时发送）
			// 注意：这里**不**删除数据库记录，只清理内存中的实时状态。
			// 因为 agent 每次重启/升级时，旧进程都会发一次 unregister，如果这里硬删
			// 会把用户手动设的备注/别名一起带走（即使新二进制立刻带着同 UUID 重连也来不及）。
			// 真正需要删机器走 DELETE /api/agents/{uuid}（uninstall-agent.sh 用的接口）。
			if env.Action == "unregister" {
				if env.UUID != "" {
					// 仅当这条连接就是当前登记的连接时才清理实时态；
					// 旧进程/旧连接迟到的 unregister 不能把新连接的登记与内存状态清掉。
					if hub.findAgent(env.UUID) == client {
						live.Remove(env.UUID)
						hub.removeAgent(env.UUID, client)
						notifyAgentGone(env.UUID)
						abortExecForAgent(env.UUID)
						broadcastAgents(hub)
						log.Printf("[ws] agent %s 主动断开（记录保留，由 DELETE 接口或离线超时处理）", env.UUID)
					}
				}
				return
			}

			// 2) Web SSH：agent 回传的 shell 输出/结束信号，按会话 id 转发给浏览器
			switch env.Action {
			case "shell_data":
				// 先查批量命令会话（服务端驱动），再回落到浏览器终端会话
				if es := findExec(env.Session); es != nil {
					feedExecData(env.Session, env.Data)
				} else {
					forwardShellData(env.Session, env.Data)
				}
				continue
			case "shell_exit":
				if ts := unregisterTerm(env.Session); ts != nil {
					ts.browser.writeJSON(map[string]string{"action": "ended", "message": "会话已结束"})
				}
				continue
			}

			// 3) 普通状态上报：只更新内存，不做 DB 写入、不广播
			// env.AgentReport 就是嵌入的那部分字段，直接取出复用（零拷贝）。
			rep := env.AgentReport
			if rep.UUID == "" {
				continue
			}
			// 首次收到带 UUID 的上报时，把该 agent 连接登记到 hub，
			// 供 Web SSH 终端网关按 uuid 找到目标客户端并下发 shell 指令。
			if agentUUID == "" {
				agentUUID = rep.UUID
				client.setPlatform(rep.Platform, rep.OS)
				if old := hub.replaceAgent(agentUUID, client); old != nil && old != client {
					// 同 uuid 已有旧连接：主动关掉它，让旧连接的 defer 立刻退出；
					// removeAgent 带身份校验，不会误删这条新连接。
					old.conn.Close()
					log.Printf("[ws] agent %s 重新登记，已关闭旧连接（platform=%s）", agentUUID, rep.Platform)
				} else {
					log.Printf("[ws] agent %s 已登记，Web SSH 可用（platform=%s）", agentUUID, rep.Platform)
				}
			}
			// 地理定位优先用公网 IPv4，其次 v6，再其次老字段 public_ip，
			// 缺失时回退到上报的内网 IP
			geoIP := rep.PublicIP4
			if geoIP == "" {
				geoIP = rep.PublicIP6
			}
			if geoIP == "" {
				geoIP = rep.PublicIP
			}
			if geoIP == "" {
				geoIP = rep.IP
			}
			country, code := "", ""
			if !isPrivateIP(geoIP) {
				country, code = lookupCountry(db, geoIP, rep.UUID)
			}
			live.ApplyReport(rep, country, code)
		}
	}
}

// ---------- 压力测试（内置引擎）----------

func stressOptionsHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(StressOptions())
	}
}

func stressStartHandler(cfg *Config, db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p StressParams
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := stressEngine.Start(p, db, hub); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "group": p.Group, "count": p.Count})
	}
}

func stressStopHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := stressEngine.Stop(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

func stressStatusHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(stressEngine.Status())
	}
}

// ---------- 访客链接 ----------

// 访客链接默认有效期 24 小时
const visitorLinkTTL = 24 * time.Hour

// visitorLinkHandler 管理员签发访客链接：生成随机 token、写入 visitor_links（带过期）、返回路径
func visitorLinkHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		token := hex.EncodeToString(b)
		now := time.Now().Unix()
		_, err := db.Exec(`INSERT INTO visitor_links (token, created_at, expires_at) VALUES (?, ?, ?)`,
			token, now, now+int64(visitorLinkTTL.Seconds()))
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"path":    "/v/" + token,
			"token":   token,
			"expires": time.Unix(now+int64(visitorLinkTTL.Seconds()), 0).UTC().Format(time.RFC3339),
		})
	}
}

// visitorLandingHandler 访客打开 /v/{token}：校验 token 未过期 → 创建访客会话 → 跳首页
func visitorLandingHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := mux.Vars(r)["token"]
		if token == "" {
			http.NotFound(w, r)
			return
		}
		var expires int64
		err := db.QueryRow(`SELECT expires_at FROM visitor_links WHERE token=?`, token).Scan(&expires)
		if err != nil || time.Now().Unix() > expires {
			http.Error(w, "link expired or invalid", http.StatusGone)
			return
		}
		st, err := createSession(db, roleVisitor)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookie,
			Value:    st,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, "/", http.StatusFound)
	}
}

// viewerWSHandler 浏览器实时订阅（需登录 session）
func viewerWSHandler(db *sql.DB, hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil || !validSession(db, c.Value) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := viewerUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		// 压缩级别取 1（最快档）：全量快照仍能压掉八成以上，而 CPU 开销只有默认档的三分之一，
		// 面板每秒推一帧、viewer 数量很少，用最快档最划算。
		conn.EnableWriteCompression(true)
		_ = conn.SetCompressionLevel(1)
		// 发送队列只留 2 帧（配合 BroadcastToViewers 的 drop-oldest）：
		// 全量快照只有最后一帧有价值，队列越深，改完分组后要回放的陈旧快照就越多。
		// 原来的 16 帧意味着最坏情况要先播完 16 帧旧状态（2500 台时约 26MB）才轮到新状态，
		// 这正是「改完分组机器跳回原组」的根源。降到 2 后陈旧回放窗口最多 1 帧。
		client := &Client{hub: hub, conn: conn, send: make(chan []byte, 2), role: "viewer"}
		hub.addViewer(client)
		go client.writePump()
		defer func() {
			hub.removeViewer(client)
			client.closeSend()
			conn.Close()
		}()
		broadcastAgents(hub)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}
}

func setupRoutes(cfg *Config, db *sql.DB, hub *Hub) http.Handler {
	r := mux.NewRouter()
	r.HandleFunc("/api/login", loginHandler(cfg, db)).Methods("POST")
	r.HandleFunc("/api/logout", logoutHandler(db)).Methods("POST")
	r.HandleFunc("/api/me", requireLogin(db, meHandler(cfg, db))).Methods("GET")
	r.HandleFunc("/api/install-command", requireAdmin(db, installCommandHandler(cfg))).Methods("GET")
	r.HandleFunc("/api/uninstall-command", requireAdmin(db, uninstallCommandHandler(cfg))).Methods("GET")
	r.HandleFunc("/api/install-command-win", requireAdmin(db, installCommandWinHandler(cfg))).Methods("GET")
	r.HandleFunc("/api/uninstall-command-win", requireAdmin(db, uninstallCommandWinHandler(cfg))).Methods("GET")
	r.HandleFunc("/api/agents", requireLogin(db, agentsHandler(db))).Methods("GET")
	r.HandleFunc("/api/agents/{uuid}/alias", requireAdmin(db, aliasHandler(db))).Methods("PUT")
	r.HandleFunc("/api/agents/{uuid}", requireAdmin(db, updateAgentHandler(db))).Methods("PATCH")
	// 批量操作（管理员）：DELETE/PATCH 作用于整批 uuid，路径不带 {uuid} 以区分单台
	r.HandleFunc("/api/agents", requireAdmin(db, batchDeleteAgentsHandler(db, hub))).Methods("DELETE")
	r.HandleFunc("/api/agents", requireAdmin(db, batchUpdateAgentsHandler(db, hub))).Methods("PATCH")
	// 批量命令下发：管理员 + Web SSH 密码，向一批机器并发执行脚本
	r.HandleFunc("/api/agents/exec", requireAdmin(db, execHandler(cfg, db, hub))).Methods("POST")
	// 自动部署规则（仅管理员）：列表/新建/更新/删除
	r.HandleFunc("/api/deploy-rules", requireAdmin(db, deployRulesListHandler(db))).Methods("GET")
	r.HandleFunc("/api/deploy-rules", requireAdmin(db, deployRulesCreateHandler(db))).Methods("POST")
	r.HandleFunc("/api/deploy-rules/{id}", requireAdmin(db, deployRulesUpdateHandler(db))).Methods("PATCH")
	r.HandleFunc("/api/deploy-rules/{id}", requireAdmin(db, deployRulesDeleteHandler(db))).Methods("DELETE")
	// 自动部署全局暂停开关：GET 公开（看状态），POST 仅管理员（切状态）
	r.HandleFunc("/api/deploy-paused", deployPausedHandler(db)).Methods("GET")
	r.HandleFunc("/api/deploy-paused", requireAdmin(db, deployPausedHandler(db))).Methods("POST")
	// 分组级管理：列表（只读）访客可看；新建/重命名/删除仅管理员
	r.HandleFunc("/api/groups", requireAdmin(db, createGroupHandler(db, hub))).Methods("POST")
	r.HandleFunc("/api/groups", requireLogin(db, listGroupsHandler(db))).Methods("GET")
	// 分组内排序偏好：GET 读取全部（登录即可），POST 保存（仅管理员）
	r.HandleFunc("/api/group-sort", requireLogin(db, groupSortAllHandler(db))).Methods("GET")
	r.HandleFunc("/api/group-sort", requireAdmin(db, groupSortSaveHandler(db))).Methods("POST")
	r.HandleFunc("/api/groups/{name}", requireAdmin(db, renameGroupHandler(db, hub))).Methods("PATCH")
	r.HandleFunc("/api/groups/{name}", requireAdmin(db, deleteGroupHandler(db, hub))).Methods("DELETE")
	r.HandleFunc("/api/agents/{uuid}", requireAgentTokenOrAdmin(cfg, db, deleteAgentHandler(db, hub))).Methods("DELETE")
	r.HandleFunc("/api/agents/{uuid}/traffic", requireLogin(db, trafficHandler(db))).Methods("GET")
	r.HandleFunc("/ws/agent", agentWSHandler(cfg, db, hub))
	r.HandleFunc("/ws/viewer", viewerWSHandler(db, hub))
	// Web SSH 终端网关与解锁：仅管理员（访客不可 SSH）
	r.HandleFunc("/ws/terminal/{uuid}", requireAdmin(db, terminalWSHandler(cfg, db, hub)))
	r.HandleFunc("/api/ssh/unlock", requireAdmin(db, unlockHandler(db))).Methods("POST")
	// 压力测试：选项/状态访客可看，启动/停止仅管理员
	r.HandleFunc("/api/stress/options", requireLogin(db, stressOptionsHandler(db))).Methods("GET")
	r.HandleFunc("/api/stress/start", requireAdmin(db, stressStartHandler(cfg, db, hub))).Methods("POST")
	r.HandleFunc("/api/stress/stop", requireAdmin(db, stressStopHandler(db, hub))).Methods("POST")
	r.HandleFunc("/api/stress/status", requireLogin(db, stressStatusHandler())).Methods("GET")
	// 访客链接：签发仅管理员，落地页免登录
	r.HandleFunc("/api/visitor/link", requireAdmin(db, visitorLinkHandler(db))).Methods("POST")
	r.HandleFunc("/v/{token}", visitorLandingHandler(db)).Methods("GET")
	// Windows 客户端自托管下载：脚本(.txt/.ps1)与 Windows agent exe 全部内嵌在服务端二进制，
	// 任意新 VPS 部署后无需 CF 隧道或额外挂载即可下发安装/卸载脚本与客户端。
	r.PathPrefix("/dl/").Handler(http.HandlerFunc(downloadHandler))
	// 静态资源缓存策略：HTML 不缓存（保证前端更新即生效）；JS/CSS 长缓存（靠 ?v= 版本号破缓存）
	fileServer := http.FileServer(http.FS(staticSubFS))
	r.PathPrefix("/").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := r.URL.Path
		if strings.HasSuffix(up, ".js") || strings.HasSuffix(up, ".css") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-store")
		}
		fileServer.ServeHTTP(w, r)
	}))
	return r
}
