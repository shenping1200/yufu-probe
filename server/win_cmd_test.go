package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRequestWSBase(t *testing.T) {
	cfg := &Config{Port: 19527}
	cases := []struct {
		name string
		req  *http.Request
		want string
	}{
		{"CF tunnel https", func() *http.Request {
			r := httptest.NewRequest("GET", "http://127.0.0.1:19527/api/install-command-win", nil)
			r.Host = "probe.shenping120.de5.net"
			r.Header.Set("X-Forwarded-Proto", "https")
			return r
		}(), "wss://probe.shenping120.de5.net"},
		{"direct http with port", httptest.NewRequest("GET", "http://198.185.149.87:19527/api/install-command-win", nil), "ws://198.185.149.87:19527"},
		{"direct http without port", httptest.NewRequest("GET", "http://198.185.149.87/api/install-command-win", nil), "ws://198.185.149.87:19527"},
		{"direct https with port", func() *http.Request {
			r := httptest.NewRequest("GET", "https://example.com:8443/api/install-command-win", nil)
			return r
		}(), "wss://example.com:8443"},
	}
	for _, c := range cases {
		if got := requestWSBase(c.req, cfg); got != c.want {
			t.Fatalf("%s: requestWSBase=%q, want %q", c.name, got, c.want)
		}
	}
}

func TestDownloadHandler(t *testing.T) {
	cases := []struct {
		path        string
		wantCT      string
		wantPrefix  string
		wantMinimum int
	}{
		{"/dl/install-agent.txt", "text/plain; charset=utf-8", "param(", 5000},
		{"/dl/uninstall-agent.txt", "text/plain; charset=utf-8", "param(", 2000},
		{"/dl/install-agent.ps1", "application/x-powershell; charset=utf-8", "param(", 5000},
		{"/dl/yufu-agent-windows-amd64.exe", "application/octet-stream", "MZ", 100000},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", c.path, nil)
		rec := httptest.NewRecorder()
		downloadHandler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d", c.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != c.wantCT {
			t.Fatalf("%s: Content-Type=%q, want %q", c.path, ct, c.wantCT)
		}
		body := rec.Body.String()
		if rec.Header().Get("Content-Type") == "application/octet-stream" {
			if rec.Body.Len() < c.wantMinimum || !strings.HasPrefix(body, c.wantPrefix) {
				t.Fatalf("%s: invalid exe body len=%d", c.path, rec.Body.Len())
			}
		} else if len(body) < c.wantMinimum || !strings.Contains(body, c.wantPrefix) {
			t.Fatalf("%s: invalid script body len=%d", c.path, len(body))
		}
	}

	// 禁止路径穿越与不存在文件
	for _, p := range []string{"/dl/../configs/server.yaml", "/dl/no-such-file.txt", "/dl/"} {
		rec := httptest.NewRecorder()
		downloadHandler(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code == http.StatusOK {
			t.Fatalf("%s should not return 200", p)
		}
	}
}

func TestSnapshotOSKind(t *testing.T) {
	s := NewServerState()
	now := time.Now().Unix()
	s.agents["win-1"] = &AgentRow{UUID: "win-1", OS: "Windows", Platform: "Microsoft Windows 10 Pro", Online: true, LastSeen: now}
	s.agents["lin-1"] = &AgentRow{UUID: "lin-1", OS: "Linux", Platform: "Ubuntu", Online: true, LastSeen: now}
	snap := s.Snapshot()
	byUUID := map[string]string{}
	for _, a := range snap {
		byUUID[a.UUID] = a.OSKind
	}
	if byUUID["win-1"] != "win" || byUUID["lin-1"] != "linux" {
		t.Fatalf("Snapshot os_kind unexpected: %+v", byUUID)
	}
}
