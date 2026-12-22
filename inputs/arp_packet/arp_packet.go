//go:build arppacket
// +build arppacket

package arp_packet

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/inputs/arp_packet/capture"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
	"github.com/google/gopacket/pcap"
)

const inputName = "arp_packet"

type ArpPacket struct {
	config.PluginConfig
	Instances []*Instance `toml:"instances"`
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &ArpPacket{}
	})
}

func (r *ArpPacket) Clone() inputs.Input {
	return &ArpPacket{}
}

func (r *ArpPacket) Name() string {
	return inputName
}

func (r *ArpPacket) GetInstances() []inputs.Instance {
	ret := make([]inputs.Instance, len(r.Instances))
	for i := 0; i < len(r.Instances); i++ {
		ret[i] = r.Instances[i]
	}
	return ret
}

// Drop stops the capture of every instance that Init started.
func (r *ArpPacket) Drop() {
	var wg sync.WaitGroup
	for _, ins := range r.Instances {
		if !ins.Initialized() {
			continue
		}
		wg.Add(1)
		// Each Close waits up to readTimeout for a pending read.
		go func(ins *Instance) {
			defer wg.Done()
			ins.Drop()
		}(ins)
	}
	wg.Wait()
}

const (
	snapshotLen = 1024
	promiscuous = false
	// readTimeout bounds how long Close waits for a blocked read, and how
	// long libpcap buffers packets before delivering them.
	readTimeout = time.Second
)

type Instance struct {
	config.InstanceConfig
	Ethdevice string `toml:"eth_device"`

	localIP string
	capture *capture.Capture
}

func (ins *Instance) GetInterfaceIpv4Addr(interfaceName string) (addr string, err error) {
	var (
		ief      *net.Interface
		addrs    []net.Addr
		ipv4Addr net.IP
	)
	if ief, err = net.InterfaceByName(interfaceName); err != nil { // get interface
		return "", err
	}
	if addrs, err = ief.Addrs(); err != nil { // get addresses
		return "", err
	}
	for _, addr := range addrs { // get ipv4 address
		if ipv4Addr = addr.(*net.IPNet).IP.To4(); ipv4Addr != nil {
			break
		}
	}
	if ipv4Addr == nil {
		return "", errors.New(fmt.Sprintf("interface %s don't have an ipv4 address", interfaceName))
	}
	return ipv4Addr.String(), nil
}

// Init returns types.ErrInstancesEmpty only for an instance without a
// device. Any other failure is a real error, so that a reload with a broken
// edit keeps the running instance instead of treating the input as empty.
func (ins *Instance) Init() error {
	if len(ins.Ethdevice) == 0 {
		return types.ErrInstancesEmpty
	}
	var err error
	ins.localIP, err = ins.GetInterfaceIpv4Addr(ins.Ethdevice)
	if err != nil {
		logx.Errorf("%v", err)
		return err
	}
	// Open device
	handle, err := pcap.OpenLive(ins.Ethdevice, snapshotLen, promiscuous, readTimeout)
	if err != nil {
		logx.Errorf("%v", err)
		return err
	}
	if err = handle.SetBPFFilter("arp"); err != nil {
		handle.Close()
		logx.Errorf("arp_packet: cannot set filter on %v : %v", ins.Ethdevice, err)
		return err
	}
	ins.capture = capture.Start(handle, handle.LinkType(), ins.localIP)
	logx.Info("start arp stat")
	return nil
}

// Drop releases the pcap handle and stops the capture goroutine.
func (ins *Instance) Drop() {
	if ins.capture != nil {
		ins.capture.Stop()
	}
}

func (ins *Instance) Gather(slist *types.SampleList) {
	if ins.capture == nil {
		return
	}
	tags := map[string]string{"sourceAddr": ins.localIP}
	req, res := ins.capture.Counts()
	fields := map[string]interface{}{
		"request_num":  req,
		"response_num": res,
	}
	slist.PushSamples(inputName, fields, tags)
}
