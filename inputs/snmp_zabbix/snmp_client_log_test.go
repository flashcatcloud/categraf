package snmp_zabbix

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

// Debug output of a cached client follows the process log when a reload
// moves it.
func TestDebugLoggerFollowsProcessLog(t *testing.T) {
	out := log.Writer()
	t.Cleanup(func() { log.SetOutput(out) })
	var before, after bytes.Buffer
	log.SetOutput(&before)

	ins := &Instance{Agents: []string{"127.0.0.1"}, Port: 161, Version: 2, Timeout: time.Second, DebugMod: true}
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

	log.SetOutput(&after)
	client.Logger.Printf("snmp debug %d", 1)
	if strings.Contains(before.String(), "snmp debug") || !strings.Contains(after.String(), "snmp debug 1") {
		t.Fatalf("debug output went to the previous log: before=%q after=%q", before.String(), after.String())
	}
}
