package arp_packet

import (
	"log"
	"net"
	"sync"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
)

// packetHandle is the part of *pcap.Handle the capture uses. Close must make
// ReadPacketData return io.EOF, which ends the packet source.
type packetHandle interface {
	gopacket.PacketDataSource
	Close()
}

// capture counts ARP requests and replies sent from localIP, reading packets
// from its handle on its own goroutine until stop.
type capture struct {
	localIP string
	handle  packetHandle
	exited  chan struct{}
	once    sync.Once

	mu     sync.RWMutex
	reqARP uint64
	resARP uint64
}

func startCapture(h packetHandle, dec gopacket.Decoder, localIP string) *capture {
	c := &capture{localIP: localIP, handle: h, exited: make(chan struct{})}
	packets := gopacket.NewPacketSource(h, dec).Packets()
	go func() {
		defer close(c.exited)
		// Read until the source closes the channel: leaving it earlier could
		// block the source goroutine on a full channel forever.
		for p := range packets {
			c.count(p)
		}
	}()
	return c
}

func (c *capture) count(p gopacket.Packet) {
	arp, ok := p.Layer(layers.LayerTypeARP).(*layers.ARP)
	if !ok {
		return
	}
	sourceAddr := net.IP(arp.SourceProtAddress).String()
	if sourceAddr != c.localIP {
		return
	}
	macs := net.HardwareAddr(arp.SourceHwAddress)
	macd := net.HardwareAddr(arp.DstHwAddress)
	dst := net.IP(arp.DstProtAddress).String()
	switch arp.Operation {
	case layers.ARPReply:
		log.Println("I! ARPResp: SourceProtAddress:", sourceAddr, " mac:", macs)
		log.Println("I! ARPResp: DstProtAddress:", dst, " mac:", macd)
		c.mu.Lock()
		c.resARP++
		c.mu.Unlock()
	case layers.ARPRequest:
		log.Println("I! ARPReq: SourceProtAddress:", sourceAddr, " mac:", macs)
		log.Println("I! ARPReq: DstProtAddress:", dst, " mac:", macd)
		c.mu.Lock()
		c.reqARP++
		c.mu.Unlock()
	}
}

func (c *capture) counts() (req, res uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.reqARP, c.resARP
}

// stop closes the handle and waits for the capture goroutine to exit. It is
// safe to call more than once.
func (c *capture) stop() {
	c.once.Do(func() {
		c.handle.Close()
		<-c.exited
	})
}
