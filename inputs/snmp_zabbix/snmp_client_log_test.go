package snmp_zabbix

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
)

// Packet traces of a cached client follow the process log and level when a
// reload changes them.
func TestDebugLoggerFollowsProcessLog(t *testing.T) {
	level := logx.GetLevel()
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(level) })
	var before, after bytes.Buffer
	logx.SetOutput(&before)
	logx.SetLevel(slog.LevelInfo)

	ins := &Instance{Agents: []string{"127.0.0.1"}, Port: 161, Version: 2, Timeout: time.Second}
	cfg, err := NewConfig(ins)
	if err != nil {
		t.Fatal(err)
	}
	m := &SNMPClientManager{config: cfg}
	client, err := m.createClient(cfg.GetAgentAddress(cfg.Agents[0]))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Conn.Close() })

	client.Logger.Printf("snmp debug %d", 0)
	logx.SetOutput(&after)
	logx.SetLevel(slog.LevelDebug)
	client.Logger.Printf("snmp debug %d", 1)
	if strings.Contains(before.String(), "snmp debug") || !strings.Contains(after.String(), "level=DEBUG msg=\"snmp debug 1\" plugin=snmp_zabbix") {
		t.Fatalf("debug output went to the previous log: before=%q after=%q", before.String(), after.String())
	}
}
