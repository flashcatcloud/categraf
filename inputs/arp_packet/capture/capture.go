// Package capture counts the ARP requests and replies a host sends, reading
// packets from a pcap handle. It needs no cgo, so it is tested without the
// arppacket build tag.
package capture

import (
	"net"
	"sync"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"

	"flashcat.cloud/categraf/pkg/logx"
)

// Handle is the part of *pcap.Handle the capture uses. Close must make
// ReadPacketData return io.EOF, which ends the packet source.
type Handle interface {
	gopacket.PacketDataSource
	Close()
}

// Capture counts ARP requests and replies sent from localIP, reading packets
// from its handle on its own goroutine until Stop.
type Capture struct {
	localIP string
	handle  Handle
	exited  chan struct{}
	once    sync.Once

	mu     sync.RWMutex
	reqARP uint64
	resARP uint64
}

// Start begins reading packets from h, decoded with dec.
func Start(h Handle, dec gopacket.Decoder, localIP string) *Capture {
	c := &Capture{localIP: localIP, handle: h, exited: make(chan struct{})}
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

func (c *Capture) count(p gopacket.Packet) {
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
		logx.Infof("ARPResp: SourceProtAddress: %v  mac: %v", sourceAddr, macs)
		logx.Infof("ARPResp: DstProtAddress: %v  mac: %v", dst, macd)
		c.mu.Lock()
		c.resARP++
		c.mu.Unlock()
	case layers.ARPRequest:
		logx.Infof("ARPReq: SourceProtAddress: %v  mac: %v", sourceAddr, macs)
		logx.Infof("ARPReq: DstProtAddress: %v  mac: %v", dst, macd)
		c.mu.Lock()
		c.reqARP++
		c.mu.Unlock()
	}
}

// Counts returns the requests and replies counted so far.
func (c *Capture) Counts() (req, res uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.reqARP, c.resARP
}

// Stop closes the handle and waits for the capture goroutine to exit. It is
// safe to call more than once.
func (c *Capture) Stop() {
	c.once.Do(func() {
		c.handle.Close()
		<-c.exited
	})
}
