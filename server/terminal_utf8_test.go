package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSplitUTF8Tail(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantValid string
		wantTail  string
	}{
		{"纯 ASCII", "hello\r\n", "hello\r\n", ""},
		{"完整中文", "中文测试\n", "中文测试\n", ""},
		{"三字节汉字被切在第1字节后", "\xe4", "", "\xe4"},
		{"三字节汉字被切在第2字节后", "\xe4\xb8", "", "\xe4\xb8"},
		{"完整汉字+半截汉字", "中\xe6\x96", "中", "\xe6\x96"},
		{"半截汉字+半截汉字", "\xe6\x96\xe5\xa4", "", "\xe6\x96\xe5\xa4"},
		{"非法字节兜底", "\xff\xfe", "", "\xff\xfe"},
	}
	for _, c := range cases {
		valid, tail := splitUTF8Tail([]byte(c.in))
		if string(valid) != c.wantValid || string(tail) != c.wantTail {
			t.Fatalf("%s: valid=%q tail=%q, want valid=%q tail=%q",
				c.name, string(valid), string(tail), c.wantValid, c.wantTail)
		}
	}
}

// 端到端验证：Windows 管道把一行中文切成多帧时，服务端拼齐后再下发给浏览器
func TestForwardShellDataUTF8Boundary(t *testing.T) {
	up := websocket.Upgrader{}
	serverConnCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConnCh <- conn
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	clientConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	serverConn := <-serverConnCh

	sid := "term-utf8-test"
	browser := &Client{conn: serverConn, role: "terminal"}
	ts := &termSession{browser: browser, uuid: "u1"}
	registerTerm(sid, ts)
	defer unregisterTerm(sid)

	full := "[OK] 中文测试：挖矿服务正常运行\r\n"
	// 故意把「中」的三个字节拆到三帧里
	frames := [][]byte{
		[]byte("[OK] "),
		[]byte("\xe4"),
		[]byte("\xb8"),
		[]byte("\xad"),
		[]byte("文测试：挖矿服务正常运行\r\n"),
	}
	// 先把所有分片按 agent 的顺序送进服务端
	for _, f := range frames {
		forwardShellData(sid, base64.StdEncoding.EncodeToString(f))
	}
	// 再从浏览器侧把服务端拼齐后下发的所有帧读完
	var got []byte
	for {
		_ = clientConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		_, raw, err := clientConn.ReadMessage()
		if err != nil {
			break
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil || m["action"] != "data" {
			t.Fatalf("unexpected frame: %s", raw)
		}
		b, err := base64.StdEncoding.DecodeString(m["data"])
		if err != nil {
			t.Fatalf("browser frame not valid base64: %v", err)
		}
		got = append(got, b...)
	}
	if string(got) != full {
		t.Fatalf("assembled=%q, want %q", string(got), full)
	}
	ts.mu.Lock()
	left := len(ts.pending)
	ts.mu.Unlock()
	if left != 0 {
		t.Fatalf("pending not flushed: %d bytes", left)
	}
}
