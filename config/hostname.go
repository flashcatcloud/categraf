package config

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
)

type HostInfoCache struct {
	name string
	ip   string
	sn   string
	sync.RWMutex
}

var HostInfo *HostInfoCache

func (c *HostInfoCache) GetHostname() string {
	c.RLock()
	n := c.name
	c.RUnlock()
	return n
}

func (c *HostInfoCache) GetIP() string {
	c.RLock()
	defer c.RUnlock()
	ip := c.ip
	return ip
}

func (c *HostInfoCache) GetSN() string {
	c.RLock()
	defer c.RUnlock()
	sn := c.sn
	return sn
}

func (c *HostInfoCache) SetHostname(name string) {
	if name == c.GetHostname() {
		return
	}

	c.Lock()
	c.name = name
	c.Unlock()
}

func (c *HostInfoCache) SetIP(ip string) {
	if ip == c.GetIP() {
		return
	}

	c.Lock()
	c.ip = ip
	c.Unlock()
}

func (c *HostInfoCache) SetSN(sn string) {
	if sn == c.GetSN() {
		return
	}

	c.Lock()
	c.sn = sn
	c.Unlock()
}

func InitHostInfo() error {
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}

	var ip string
	if ip = os.Getenv("HOSTIP"); ip == "" {
		nip, err := GetOutboundIP()
		if err != nil {
			return err
		}
		ip = fmt.Sprint(nip)
	}
	var sn string
	// allow sn empty
	sn, _ = GetBiosSn()
	HostInfo = &HostInfoCache{
		name: hostname,
		ip:   fmt.Sprint(ip),
		sn:   sn,
	}

	go HostInfo.update()

	return nil
}

func (c *HostInfoCache) update() {
	for {
		time.Sleep(time.Minute)
		c.refresh()
	}
}

// hostIPMu orders the periodic IP refresh with Reload, which holds it from
// before it reads the active snapshot until it commits or rolls back. A
// refresh therefore probes with the policy that stays active and cannot
// overwrite the IP a reload or its rollback stored. Lock order: reloadMu,
// then hostIPMu.
var hostIPMu sync.Mutex

func (c *HostInfoCache) refresh() {
	name, err := os.Hostname()
	if err != nil {
		logx.Errorf("failed to get hostname: %v", err)
	} else {
		c.SetHostname(name)
	}
	c.refreshIP()
	sn, err := GetBiosSn()
	if err == nil {
		c.SetSN(sn)
	}
}

func (c *HostInfoCache) refreshIP() {
	hostIPMu.Lock()
	defer hostIPMu.Unlock()
	if ip := os.Getenv("HOSTIP"); ip != "" {
		c.SetIP(ip)
		return
	}
	nip, err := GetOutboundIP()
	if err != nil {
		logx.Errorf("failed to get ip: %v", err)
		return
	}
	c.SetIP(fmt.Sprint(nip))
}

// candidateIP holds the host IP probed for a configuration under
// preparation, so expanding $ip in that snapshot, for example in
// http.address, already sees it while the active snapshot keeps the cached IP.
var candidateIP atomic.Pointer[hostIPCandidate]

type hostIPCandidate struct {
	c  *ConfigType
	ip string
}

func (c *ConfigType) candidateHostIP() (string, bool) {
	if p := candidateIP.Load(); p != nil && p.c == c {
		return p.ip, true
	}
	return "", false
}

// probeHostIP probes the host IP of a configuration that is not active yet,
// using its writers and agent.writer policy. It reports false when HOSTIP is
// set or the probe fails, so the cached value stays.
func probeHostIP(c *ConfigType, n NetworkFamily) (string, bool) {
	if HostInfo == nil || os.Getenv("HOSTIP") != "" {
		return "", false
	}
	ip, err := outboundIP(c.Writers, n.MustModule(ModuleAgentWriter))
	if err != nil {
		logx.Warnf("host ip probe failed during reload, keeping the previous value: %v", err)
		return "", false
	}
	return fmt.Sprint(ip), true
}

// setHostIP stores the IP probed for an activated configuration and returns
// a function restoring the previous value.
func setHostIP(ip string) (restore func()) {
	h := HostInfo
	prev := h.GetIP()
	if ip != prev {
		h.SetIP(ip)
		logx.Infof("host ip changed to %s after reload", ip)
	}
	return func() { h.SetIP(prev) }
}
