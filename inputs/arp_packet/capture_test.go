package arp_packet

import (
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
)

// fakeHandle behaves like *pcap.Handle: reads block until a packet arrives,
// and every read after Close returns io.EOF. With endless set, a packet is
// always available, like a busy link.
type fakeHandle struct {
	packets chan []byte
	endless []byte
	closed  chan struct{}
	once    sync.Once
}

func newFakeHandle() *fakeHandle {
	return &fakeHandle{packets: make(chan []byte, 16), closed: make(chan struct{})}
}

func (h *fakeHandle) ReadPacketData() ([]byte, gopacket.CaptureInfo, error) {
	select {
	case <-h.closed:
		return nil, gopacket.CaptureInfo{}, io.EOF
	default:
	}
	if h.endless != nil {
		return h.endless, gopacket.CaptureInfo{CaptureLength: len(h.endless), Length: len(h.endless)}, nil
	}
	select {
	case <-h.closed:
		return nil, gopacket.CaptureInfo{}, io.EOF
	case b := <-h.packets:
		return b, gopacket.CaptureInfo{CaptureLength: len(b), Length: len(b)}, nil
	}
}

func (h *fakeHandle) Close() { h.once.Do(func() { close(h.closed) }) }

func arpFrame(t *testing.T, op uint16, src string) []byte {
	t.Helper()
	mac := net.HardwareAddr{0, 1, 2, 3, 4, 5}
	eth := &layers.Ethernet{SrcMAC: mac, DstMAC: layers.EthernetBroadcast, EthernetType: layers.EthernetTypeARP}
	arp := &layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         op,
		SourceHwAddress:   mac,
		SourceProtAddress: net.ParseIP(src).To4(),
		DstHwAddress:      make([]byte, 6),
		DstProtAddress:    net.ParseIP("10.0.0.9").To4(),
	}
	buf := gopacket.NewSerializeBuffer()
	if err := gopacket.SerializeLayers(buf, gopacket.SerializeOptions{}, eth, arp); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func ipv4Frame(t *testing.T) []byte {
	t.Helper()
	eth := &layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: layers.EthernetBroadcast, EthernetType: layers.EthernetTypeIPv4}
	ip := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolUDP,
		SrcIP: net.ParseIP("10.0.0.1").To4(), DstIP: net.ParseIP("10.0.0.9").To4()}
	buf := gopacket.NewSerializeBuffer()
	if err := gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true}, eth, ip); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCaptureCountsOwnARP(t *testing.T) {
	h := newFakeHandle()
	c := startCapture(h, layers.LinkTypeEthernet, "10.0.0.1")
	h.packets <- arpFrame(t, layers.ARPRequest, "10.0.0.1")
	h.packets <- arpFrame(t, layers.ARPRequest, "10.0.0.1")
	h.packets <- arpFrame(t, layers.ARPReply, "10.0.0.1")
	h.packets <- arpFrame(t, layers.ARPRequest, "10.0.0.2") // another host
	h.packets <- ipv4Frame(t)                                // no ARP layer
	deadline := time.Now().Add(5 * time.Second)
	for {
		if req, res := c.counts(); req == 2 && res == 1 && len(h.packets) == 0 {
			break
		}
		if time.Now().After(deadline) {
			req, res := c.counts()
			t.Fatalf("counts req=%d res=%d, want 2 and 1", req, res)
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.stop()
	if req, res := c.counts(); req != 2 || res != 1 {
		t.Fatalf("counts after stop req=%d res=%d, want 2 and 1", req, res)
	}
}

// A replaced instance must not leave its capture running, even on a busy
// link where the packet channel is full when the handle closes.
func TestCaptureStopReleasesGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	for i := 0; i < 5; i++ {
		h := newFakeHandle()
		h.endless = arpFrame(t, layers.ARPRequest, "10.0.0.2")
		c := startCapture(h, layers.LinkTypeEthernet, "10.0.0.1")
		time.Sleep(20 * time.Millisecond)
		stopped := make(chan struct{})
		go func() { c.stop(); c.stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("stop did not return")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+1 {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines leaked: %d before, %d after", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
