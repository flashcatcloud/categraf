package snmp_zabbix

import "testing"

func TestBuildTagsSNMPIndex(t *testing.T) {
	c := &SNMPCollector{}
	for _, tc := range []struct {
		key, iface, index string
		hasIndex          bool
	}{
		{"net.if.in[ifHCInOctets.12]", "ifHCInOctets.12", "12", true},
		{"net.if.in[1.3.6.7]", "1.3.6.7", "7", true},
		{"net.if.in[.7]", ".7", "7", true},
		{"net.if.in[eth0]", "eth0", "", false},
		{"net.if.in[ifHCInOctets.]", "ifHCInOctets.", "", false},
		{"net.if.in[]", "", "", false},
	} {
		tags := c.buildTags("127.0.0.1:161", MonitorItem{Key: tc.key})
		index, ok := tags["snmp_index"]
		if tags["interface_index"] != tc.iface || index != tc.index || ok != tc.hasIndex {
			t.Errorf("buildTags(%q): interface_index=%q snmp_index=%q (set=%v)", tc.key, tags["interface_index"], index, ok)
		}
	}
}
