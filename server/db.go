package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// AgentRow 单台机器的聚合状态（含本月累计流量）
type AgentRow struct {
	UUID        string  `json:"uuid"`
	Alias       string  `json:"alias"`
	Hostname    string  `json:"hostname"`
	IP          string  `json:"ip"`
	PublicIP    string  `json:"public_ip"`
	PublicIP4   string  `json:"public_ip4"`
	PublicIP6   string  `json:"public_ip6"`
	BootTime    int64   `json:"boot_time"`
	Uptime      int64   `json:"uptime"`
	CPU         float64 `json:"cpu"`
	CPUCount    int     `json:"cpu_count"`
	MemUsed     float64 `json:"mem_used"`
	MemTotal    float64 `json:"mem_total"`
	DiskUsed    float64 `json:"disk_used"`
	DiskTotal   float64 `json:"disk_total"`
	RxRate      float64 `json:"rx_rate"`
	TxRate      float64 `json:"tx_rate"`
	Online      bool    `json:"online"`
	LastSeen    int64   `json:"last_seen"`
	CreatedAt   int64   `json:"created_at"`
	Country     string  `json:"country"`
	CountryCode string  `json:"country_code"`
	OS          string  `json:"os"`
	Platform    string  `json:"platform"`
	OSKind      string  `json:"os_kind"` // 派生平台："win" / "linux"，供前端区分 Windows 与 Linux 显示
	Remark      string  `json:"remark"`
	Group       string  `json:"group"`
	RxMonth     float64 `json:"rx_month"`
	TxMonth     float64 `json:"tx_month"`
	// ExpireAt VPS 到期时间（Unix 秒）。为 nil 表示未设置。
	ExpireAt *int64 `json:"expire_at"`
}

// MonthlyTraffic 自然月流量历史
type MonthlyTraffic struct {
	YearMonth string  `json:"year_month"`
	RxTotal   float64 `json:"rx_total"`
	TxTotal   float64 `json:"tx_total"`
	UpdatedAt int64   `json:"updated_at"`
}

// InitDB 初始化 SQLite 并建表（modernc 纯 Go 驱动，无需 CGO）
func InitDB(path string) (*sql.DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 单写，避免并发写锁
	if _, err = db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return nil, err
	}
	// 性能修复（2026-09-26）：675 VPS 宿主网络盘极慢（~77ms/次写、util 97.5%），
	// SQLite 默认 synchronous=FULL 会对每个事务 fsync，被慢盘放大成持续 iowait 打满（CPU 显示 100%）。
	// WAL 模式下 synchronous=NORMAL 仅在 checkpoint 边界 fsync，仍对应用层崩溃安全
	//（仅硬断电可能丢失 ≤1 个 checkpoint 的写入，监控探针可接受），彻底去除每事务 fsync。
	if _, err = db.Exec(`PRAGMA synchronous=NORMAL`); err != nil {
		return nil, err
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS agents (
			uuid TEXT PRIMARY KEY,
			alias TEXT DEFAULT '',
			hostname TEXT DEFAULT '',
			ip TEXT DEFAULT '',
			boot_time INTEGER DEFAULT 0,
			uptime INTEGER DEFAULT 0,
		cpu REAL DEFAULT 0,
		cpu_count INTEGER DEFAULT 0,
		mem_used REAL DEFAULT 0,
			mem_total REAL DEFAULT 0,
			disk_used REAL DEFAULT 0,
			disk_total REAL DEFAULT 0,
			rx_rate REAL DEFAULT 0,
			tx_rate REAL DEFAULT 0,
		online INTEGER DEFAULT 1,
		last_seen INTEGER DEFAULT 0,
		created_at INTEGER DEFAULT 0,
		country TEXT DEFAULT '',
		country_code TEXT DEFAULT '',
		os TEXT DEFAULT '',
		platform TEXT DEFAULT '',
		remark TEXT DEFAULT ''
	)`,
		`CREATE TABLE IF NOT EXISTS traffic_monthly (
			uuid TEXT,
			year_month TEXT,
			rx_total REAL DEFAULT 0,
			tx_total REAL DEFAULT 0,
			updated_at INTEGER DEFAULT 0,
			PRIMARY KEY (uuid, year_month)
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token TEXT PRIMARY KEY,
			created_at INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS groups (
			name TEXT PRIMARY KEY,
			created_at INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS ssh_lock (
			uuid TEXT PRIMARY KEY,
			fail_count INTEGER DEFAULT 0,
			locked_until INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS visitor_links (
			token TEXT PRIMARY KEY,
			created_at INTEGER DEFAULT 0,
			expires_at INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS deploy_rules (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT DEFAULT '',
			source_groups TEXT DEFAULT '[]',
			command TEXT DEFAULT '',
			target_group TEXT DEFAULT '',
			fail_group TEXT DEFAULT '',
			enabled INTEGER DEFAULT 1,
			concurrency INTEGER DEFAULT 50,
			timeout INTEGER DEFAULT 60,
			ssh_password_enc TEXT DEFAULT '',
			success_keywords TEXT DEFAULT '',
			cpu_max REAL DEFAULT 0,
			check_xmrig INTEGER DEFAULT 0,
			self_heal INTEGER DEFAULT 0,
			xmrig_idle_redeploy INTEGER DEFAULT 0,
			platform TEXT DEFAULT 'linux',
			created_at INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS kv (
			k TEXT PRIMARY KEY,
			v TEXT DEFAULT ''
		)`,
		// 分组内排序偏好：custom 模式下的自定义顺序（按分组 + 顺序号）。
		// 排序模式（default/uptime_asc/uptime_desc/custom）存于 kv 的 sort_mode:<grp>。
		// grp 为空串 "" 表示「全部」视图；与真实分组共用同一张表。
		`CREATE TABLE IF NOT EXISTS group_sort (
			grp TEXT,
			uuid TEXT,
			sort_order INTEGER DEFAULT 0,
			PRIMARY KEY (grp, uuid)
		)`,
	}
	for _, s := range stmts {
		if _, err = db.Exec(s); err != nil {
			return nil, err
		}
	}
	// 关键查询索引（幂等，已存在则静默忽略）。agents 表几百~上千行时，
	// 按 group_name / online / last_seen 过滤与排序从全表扫描降到索引命中。
	// 清理 hardening 期间误加的冗余索引（#顺手）：
	//  - idx_ssh_lock_uuid：ssh_lock 表主键本就在 uuid 列，索引冗余
	//  - idx_agents_online：online 仅 0/1 两值，选择性极差，索引几乎无用且拖慢写入
	_, _ = db.Exec(`DROP INDEX IF EXISTS idx_ssh_lock_uuid`)
	_, _ = db.Exec(`DROP INDEX IF EXISTS idx_agents_online`)
	idxStmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_agents_group ON agents(group_name)`,
		`CREATE INDEX IF NOT EXISTS idx_agents_last_seen ON agents(last_seen)`,
		`CREATE INDEX IF NOT EXISTS idx_agents_created ON agents(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_created ON sessions(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_visitor_expires ON visitor_links(expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_traffic_ym ON traffic_monthly(year_month)`,
	}
	for _, s := range idxStmts {
		_, _ = db.Exec(s)
	}
	// 兼容旧库：补加后续新增列（已存在则忽略错误）
	db.Exec(`ALTER TABLE agents ADD COLUMN cpu_count INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE agents ADD COLUMN country TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE agents ADD COLUMN country_code TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE agents ADD COLUMN os TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE agents ADD COLUMN platform TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE agents ADD COLUMN remark TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE agents ADD COLUMN expire_at INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE agents ADD COLUMN group_name TEXT DEFAULT ''`)
	// 会话区分管理员/访客
	db.Exec(`ALTER TABLE sessions ADD COLUMN role TEXT NOT NULL DEFAULT 'admin'`)
	// 自动部署：每台机器的部署状态（pending 待部署 / done 已成功 / failed 已失败）
	db.Exec(`ALTER TABLE agents ADD COLUMN deploy_state TEXT DEFAULT 'pending'`)
	// 自动部署增强：CPU 上限门槛、部署前 xmrig 进程检查、自愈模式（旧库幂等补列，默认 0 保持原行为）
	db.Exec(`ALTER TABLE deploy_rules ADD COLUMN cpu_max REAL DEFAULT 0`)
	db.Exec(`ALTER TABLE deploy_rules ADD COLUMN check_xmrig INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE deploy_rules ADD COLUMN self_heal INTEGER DEFAULT 0`)
	// 近零 CPU 僵死挖矿进程自愈：默认 0（关闭），旧规则行为完全不变
	db.Exec(`ALTER TABLE deploy_rules ADD COLUMN xmrig_idle_redeploy INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE deploy_rules ADD COLUMN platform TEXT DEFAULT 'linux'`)
	return db, nil
}

// upsertAgentSQL 是 agents 表 UPSERT 的唯一 SQL 来源。
// 刻意抽成常量：批量落库（UpsertAgentTx）与单条落库（UpsertAgent）必须共用同一份 SQL，
// 一旦两处各自维护、将来只改了其中一处，批量路径写进去的字段就会与单条路径不一致，
// 表现为"重启前后机器信息对不上"，且极难排查。
const upsertAgentSQL = `INSERT INTO agents
		(uuid, alias, hostname, ip, boot_time, uptime, cpu, cpu_count, mem_used, mem_total, disk_used, disk_total, rx_rate, tx_rate, online, last_seen, created_at, country, country_code, os, platform)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(uuid) DO UPDATE SET
			hostname=excluded.hostname, ip=excluded.ip, boot_time=excluded.boot_time, uptime=excluded.uptime,
			cpu=excluded.cpu, cpu_count=excluded.cpu_count, mem_used=excluded.mem_used, mem_total=excluded.mem_total,
			disk_used=excluded.disk_used, disk_total=excluded.disk_total,
			rx_rate=excluded.rx_rate, tx_rate=excluded.tx_rate, online=excluded.online, last_seen=excluded.last_seen,
			country = CASE WHEN excluded.country='' THEN agents.country ELSE excluded.country END,
			country_code = CASE WHEN excluded.country_code='' THEN agents.country_code ELSE excluded.country_code END,
			os = CASE WHEN excluded.os='' THEN agents.os ELSE excluded.os END,
			platform = CASE WHEN excluded.platform='' THEN agents.platform ELSE excluded.platform END`

// addTrafficSQL 是 traffic_monthly 表 UPSERT 的唯一 SQL 来源（同上，防双份维护漂移）。
const addTrafficSQL = `INSERT INTO traffic_monthly (uuid, year_month, rx_total, tx_total, updated_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(uuid, year_month) DO UPDATE SET
			rx_total = rx_total + excluded.rx_total,
			tx_total = tx_total + excluded.tx_total,
			updated_at = excluded.updated_at`

// upsertAgentArgs 按 upsertAgentSQL 的占位符顺序组装参数。
func upsertAgentArgs(a AgentRow, now int64) []any {
	online := 0
	if a.Online {
		online = 1
	}
	return []any{a.UUID, a.Alias, a.Hostname, a.IP, a.BootTime, a.Uptime, a.CPU, a.CPUCount,
		a.MemUsed, a.MemTotal, a.DiskUsed, a.DiskTotal, a.RxRate, a.TxRate, online, now,
		a.CreatedAt, a.Country, a.CountryCode, a.OS, a.Platform}
}

// UpsertAgent 写入/更新机器的实时状态（落库用，在线状态以 a.Online 为准）
func UpsertAgent(db *sql.DB, a AgentRow) error {
	_, err := db.Exec(upsertAgentSQL, upsertAgentArgs(a, time.Now().Unix())...)
	return err
}

// UpsertAgentTx 与 UpsertAgent 语义完全一致，但在调用方给定的事务内执行。
// 供 Flush 的批量落库使用：把一轮内成百上千条 UPSERT 合并进同一个事务，
// 提交次数从 N 次降为 1 次，SQLite 的 WAL 写入量随之下降一个数量级（见 state.go Flush）。
func UpsertAgentTx(tx *sql.Tx, a AgentRow) error {
	_, err := tx.Exec(upsertAgentSQL, upsertAgentArgs(a, time.Now().Unix())...)
	return err
}

// AddTraffic 将本次上报的流量增量累加到当前自然月
func AddTraffic(db *sql.DB, uuid, yearMonth string, rxDelta, txDelta float64) error {
	_, err := db.Exec(addTrafficSQL, uuid, yearMonth, rxDelta, txDelta, time.Now().Unix())
	return err
}

// AddTrafficTx 与 AddTraffic 语义一致，但在给定事务内执行（批量落库用）。
// now 由调用方传入，保证同一批流量行的时间戳一致，便于对账。
func AddTrafficTx(tx *sql.Tx, uuid, yearMonth string, rxDelta, txDelta float64, now int64) error {
	_, err := tx.Exec(addTrafficSQL, uuid, yearMonth, rxDelta, txDelta, now)
	return err
}

// GetKV 读取全局键值（用于持久化「自动部署是否暂停」等开关状态），缺省返回 def
func GetKV(db *sql.DB, key, def string) string {
	var v sql.NullString
	err := db.QueryRow(`SELECT v FROM kv WHERE k=?`, key).Scan(&v)
	if err != nil || !v.Valid {
		return def
	}
	return v.String
}

// SetKV 写入全局键值
func SetKV(db *sql.DB, key, val string) error {
	_, err := db.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, val)
	return err
}

// SetAlias 设置机器别名
func SetAlias(db *sql.DB, uuid, alias string) error {
	_, err := db.Exec(`UPDATE agents SET alias=? WHERE uuid=?`, alias, uuid)
	return err
}

// ListAgents 返回所有机器，带当前自然月累计流量
// 排序：按添加时间 created_at 升序（旧的在最前），同秒用 uuid 兜底，保证稳定不抖动
func ListAgents(db *sql.DB, yearMonth string) ([]AgentRow, error) {
	rows, err := db.Query(`SELECT a.uuid, a.alias, a.hostname, a.ip, a.boot_time, a.uptime,
		a.cpu, a.cpu_count, a.mem_used, a.mem_total, a.disk_used, a.disk_total, a.rx_rate, a.tx_rate, a.online, a.last_seen, a.created_at, a.country, a.country_code, a.os, a.platform, a.remark, a.group_name, a.expire_at,
		COALESCE(t.rx_total,0), COALESCE(t.tx_total,0)
		FROM agents a
		LEFT JOIN traffic_monthly t ON a.uuid=t.uuid AND t.year_month=?
		ORDER BY a.created_at ASC, a.uuid ASC`, yearMonth)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentRow = make([]AgentRow, 0)
	for rows.Next() {
		var a AgentRow
		var online int
		var expireAt sql.NullInt64
		if err := rows.Scan(&a.UUID, &a.Alias, &a.Hostname, &a.IP, &a.BootTime, &a.Uptime,
			&a.CPU, &a.CPUCount, &a.MemUsed, &a.MemTotal, &a.DiskUsed, &a.DiskTotal, &a.RxRate, &a.TxRate,
			&online, &a.LastSeen, &a.CreatedAt, &a.Country, &a.CountryCode, &a.OS, &a.Platform, &a.Remark, &a.Group, &expireAt,
			&a.RxMonth, &a.TxMonth); err != nil {
			return nil, err
		}
		a.Online = online == 1
		if expireAt.Valid && expireAt.Int64 > 0 {
			v := expireAt.Int64
			a.ExpireAt = &v
		}
		out = append(out, a)
	}
	return out, nil
}

// UpdateAgent 部分更新某台机器：仅更新传入的非 nil 字段，其余列保持不变——
// 修复「PATCH 漏传字段被静默清空」的契约缺陷（#5）。
// group 非 nil 且非空时同步注册进 groups 表；expireAt 非 nil 时写入（指针值，0 视为清空）。
func UpdateAgent(db *sql.DB, uuid string, alias, remark, group *string, expireAt *int64) error {
	var sets []string
	var args []interface{}
	if alias != nil {
		sets = append(sets, "alias=?")
		args = append(args, *alias)
	}
	if remark != nil {
		sets = append(sets, "remark=?")
		args = append(args, *remark)
	}
	if group != nil {
		sets = append(sets, "group_name=?")
		args = append(args, *group)
		if *group != "" {
			_, _ = db.Exec(`INSERT OR IGNORE INTO groups (name, created_at) VALUES (?, ?)`, *group, time.Now().Unix())
		}
	}
	if expireAt != nil {
		var v sql.NullInt64
		if *expireAt != 0 {
			v = sql.NullInt64{Int64: *expireAt, Valid: true}
		}
		sets = append(sets, "expire_at=?")
		args = append(args, v)
	}
	if len(sets) == 0 {
		return nil
	}
	q := "UPDATE agents SET "
	for i, s := range sets {
		if i > 0 {
			q += ", "
		}
		q += s
	}
	q += " WHERE uuid=?"
	args = append(args, uuid)
	_, err := db.Exec(q, args...)
	return err
}

// DeleteAgent 删除一台机器及其全部流量历史（主动注销 / 管理员移除）。
// 返回受影响的行数，便于调用方判断 UUID 是否存在。
func DeleteAgent(db *sql.DB, uuid string) error {
	if _, err := db.Exec(`DELETE FROM traffic_monthly WHERE uuid=?`, uuid); err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM agents WHERE uuid=?`, uuid); err != nil {
		return err
	}
	return nil
}

// RenameGroup 重命名分组：同步更新 groups 表（注册表）与 agents.group_name，返回受影响行数（agent 数）。
func RenameGroup(db *sql.DB, oldName, newName string) (int64, error) {
	if _, err := db.Exec(`UPDATE groups SET name=? WHERE name=?`, newName, oldName); err != nil {
		return 0, err
	}
	res, err := db.Exec(`UPDATE agents SET group_name=? WHERE group_name=?`, newName, oldName)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteGroup 删除分组：先把 groups 表中的注册项删掉，再把 agents.group_name 置空，返回受影响行数（agent 数）。
func DeleteGroup(db *sql.DB, name string) (int64, error) {
	if _, err := db.Exec(`DELETE FROM groups WHERE name=?`, name); err != nil {
		return 0, err
	}
	res, err := db.Exec(`UPDATE agents SET group_name='' WHERE group_name=?`, name)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// AddGroup 注册一个新分组（用于「+ 新建分组」按钮）。已存在则忽略。
func AddGroup(db *sql.DB, name string) error {
	_, err := db.Exec(`INSERT OR IGNORE INTO groups (name, created_at) VALUES (?, ?)`, name, time.Now().Unix())
	return err
}

// ListGroups 返回所有已注册分组名（按名称排序）。
func ListGroups(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// ---------- 分组内排序偏好（后端持久化）----------

// GetAllGroupSort 返回所有分组的排序偏好（mode + 自定义顺序）。
// key 为分组名；空串 "" 表示「全部」视图。仅返回「有过配置」的分组。
func GetAllGroupSort(db *sql.DB) (map[string]map[string]interface{}, error) {
	out := map[string]map[string]interface{}{}
	rows, err := db.Query(`SELECT k, v FROM kv WHERE k LIKE 'sort_mode:%'`)
	if err != nil {
		return nil, err
	}
	grps := []string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return nil, err
		}
		grp := strings.TrimPrefix(k, "sort_mode:")
		grps = append(grps, grp)
		out[grp] = map[string]interface{}{"mode": v, "order": []string{}}
	}
	rows.Close()
	for _, grp := range grps {
		orows, err := db.Query(`SELECT uuid FROM group_sort WHERE grp=? ORDER BY sort_order ASC`, grp)
		if err != nil {
			return nil, err
		}
		order := []string{}
		for orows.Next() {
			var u string
			if err := orows.Scan(&u); err != nil {
				orows.Close()
				return nil, err
			}
			order = append(order, u)
		}
		orows.Close()
		out[grp]["order"] = order
	}
	return out, nil
}

// SetGroupSort 保存某分组的排序偏好：mode 写入 kv，order 全量覆盖 group_sort 表（自带清理旧项）。
// mode 仅允许：default / uptime_asc / uptime_desc / custom；非法值回退 default。
func SetGroupSort(db *sql.DB, grp, mode string, order []string) error {
	valid := map[string]bool{"default": true, "uptime_asc": true, "uptime_desc": true, "custom": true}
	if !valid[mode] {
		mode = "default"
	}
	if err := SetKV(db, "sort_mode:"+grp, mode); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM group_sort WHERE grp=?`, grp); err != nil {
		tx.Rollback()
		return err
	}
	for i, u := range order {
		if u == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO group_sort (grp, uuid, sort_order) VALUES (?, ?, ?)`, grp, u, i); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// GetTrafficHistory 返回某机器各自然月流量历史
func GetTrafficHistory(db *sql.DB, uuid string) ([]MonthlyTraffic, error) {
	rows, err := db.Query(`SELECT year_month, rx_total, tx_total, updated_at FROM traffic_monthly WHERE uuid=? ORDER BY year_month`, uuid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MonthlyTraffic
	for rows.Next() {
		var m MonthlyTraffic
		if err := rows.Scan(&m.YearMonth, &m.RxTotal, &m.TxTotal, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// ---------- Web SSH 锁定（落盘持久化）----------
// 规则：某客户端 SSH 密码连续错误 5 次 → 锁定 24 小时；24h 后自动解锁；
// 密码正确时清零失败计数。锁定状态存 ssh_lock 表，服务端重启不丢。

// GetSSHLock 读取某 (uuid, 来源IP) 的 SSH 失败计数与锁定截止时间（Unix 秒）。
// 锁定维度为「目标机器 + 爆破来源 IP」复合键，避免攻击者靠轮换 uuid 重置尝试次数。
// 无记录时返回 (0,0,nil)，表示从未失败、未锁定。
func GetSSHLock(db *sql.DB, uuid, ip string) (failCount int, lockedUntil int64, err error) {
	key := uuid + "|" + ip
	err = db.QueryRow(`SELECT fail_count, locked_until FROM ssh_lock WHERE uuid=?`, key).
		Scan(&failCount, &lockedUntil)
	if err == sql.ErrNoRows {
		return 0, 0, nil
	}
	return
}

// RecordSSHFailure 记录一次密码失败，返回是否因此被锁定以及锁定截止时间。
// 失败达到 5 次即锁定 24 小时（locked_until = now+24h）。
func RecordSSHFailure(db *sql.DB, uuid, ip string) (locked bool, lockedUntil int64, err error) {
	key := uuid + "|" + ip
	now := time.Now().Unix()
	fail, until, _ := GetSSHLock(db, uuid, ip)
	fail++
	if fail >= 5 {
		lockedUntil = now + 24*3600
		locked = true
	} else {
		lockedUntil = until
	}
	_, err = db.Exec(`INSERT INTO ssh_lock (uuid, fail_count, locked_until) VALUES (?,?,?)
		ON CONFLICT(uuid) DO UPDATE SET fail_count=excluded.fail_count, locked_until=excluded.locked_until`,
		key, fail, lockedUntil)
	return
}

// ResetSSHLock 密码正确时调用：清除该 (uuid, ip) 的失败计数与锁定记录。
// 用 DELETE 而非写 0，避免 ssh_lock 表只增不减、长期累积无效行（#顺手）。
// GetSSHLock 对缺失行返回 (0,0,nil)，与 fail_count=0 语义等价。
func ResetSSHLock(db *sql.DB, uuid, ip string) error {
	key := uuid + "|" + ip
	_, err := db.Exec(`DELETE FROM ssh_lock WHERE uuid = ?`, key)
	return err
}

// UnlockSSH 手动解锁单台客户端（管理员介入）。按机器 uuid 解除其名下所有来源 IP 的锁。
func UnlockSSH(db *sql.DB, uuid string) error {
	_, err := db.Exec(`DELETE FROM ssh_lock WHERE uuid = ? OR uuid LIKE ?`, uuid, uuid+"|%")
	return err
}

// UnlockAllSSH 一键解除全部 SSH 锁定（运维兜底）。
func UnlockAllSSH(db *sql.DB) error {
	_, err := db.Exec(`DELETE FROM ssh_lock`)
	return err
}

// SetAgentGroup 仅改分组（不动其它字段），并顺带把分组注册进 groups 表。
func SetAgentGroup(db *sql.DB, uuid, group string) error {
	if group != "" {
		_, _ = db.Exec(`INSERT OR IGNORE INTO groups (name, created_at) VALUES (?, ?)`, group, time.Now().Unix())
	}
	_, err := db.Exec(`UPDATE agents SET group_name=? WHERE uuid=?`, group, uuid)
	return err
}

// SetAgentRemark 仅改备注（不动其它字段）。
func SetAgentRemark(db *sql.DB, uuid, remark string) error {
	_, err := db.Exec(`UPDATE agents SET remark=? WHERE uuid=?`, remark, uuid)
	return err
}

// SetAgentExpire 仅改到期时间（nil 表示清空）。
func SetAgentExpire(db *sql.DB, uuid string, expireAt *int64) error {
	var v sql.NullInt64
	if expireAt != nil {
		v = sql.NullInt64{Int64: *expireAt, Valid: true}
	}
	_, err := db.Exec(`UPDATE agents SET expire_at=? WHERE uuid=?`, v, uuid)
	return err
}
