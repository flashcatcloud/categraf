package net_response

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/types"
)

const (
	inputName = "net_response"

	Success          uint64 = 0
	Timeout          uint64 = 1
	ConnectionFailed uint64 = 2
	ReadFailed       uint64 = 3
	StringMismatch   uint64 = 4
)

type Instance struct {
	config.InstanceConfig

	Targets     []string        `toml:"targets"`
	Protocol    string          `toml:"protocol"`
	Timeout     config.Duration `toml:"timeout"`
	ReadTimeout config.Duration `toml:"read_timeout"`
	Send        string          `toml:"send"`
	Expect      string          `toml:"expect"`

	Mappings map[string]map[string]string `toml:"mappings"`

	// policy is the address-family policy captured at Init.
	policy    netx.FamilyPolicy
	policySet bool
}

// familyPolicy returns the policy captured at Init, or resolves it for an
// instance used without Init.
func (ins *Instance) familyPolicy() netx.FamilyPolicy {
	if ins.policySet {
		return ins.policy
	}
	return ins.FamilyPolicy()
}

func (ins *Instance) Init() error {
	if len(ins.Targets) == 0 {
		return types.ErrInstancesEmpty
	}

	ins.policy, ins.policySet = ins.FamilyPolicy(), true

	if ins.Protocol == "" {
		ins.Protocol = "tcp"
	}

	if err := ins.policy.CheckNetwork(ins.Protocol); err != nil {
		return fmt.Errorf("protocol: %w", err)
	}

	if ins.Timeout == 0 {
		ins.Timeout = config.Duration(time.Second)
	}

	if ins.ReadTimeout == 0 {
		ins.ReadTimeout = config.Duration(3 * time.Second)
	}

	if ins.Protocol == "udp" && ins.Send == "" {
		ins.Send = "X"
	}

	if ins.Protocol == "udp" && ins.Expect == "" {
		ins.Expect = ""
	}

	for i := 0; i < len(ins.Targets); i++ {
		target := ins.Targets[i]

		host, port, err := net.SplitHostPort(target)
		if err != nil {
			return fmt.Errorf("failed to split host port, target: %s, error: %v", target, err)
		}

		if host == "" {
			ins.Targets[i] = "localhost:" + port
		}

		if port == "" {
			return errors.New("bad port, target: " + target)
		}

		// A configured ip_family rejects literal targets of the other
		// family; PREFER_IPV4_STACK keeps failing them at gather time.
		if ip := net.ParseIP(host); ip != nil && ins.policy.Fixed() && !ins.policy.Compatibility() && !ins.policy.AllowsIP(ip) {
			return fmt.Errorf("target %s conflicts with ip_family %s", target, ins.policy)
		}
	}

	return nil
}

type NetResponse struct {
	config.PluginConfig
	Instances []*Instance `toml:"instances"`

	Mappings map[string]map[string]string `toml:"mappings"`
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &NetResponse{}
	})
}

func (n *NetResponse) Clone() inputs.Input {
	return &NetResponse{}
}

func (n *NetResponse) Name() string {
	return inputName
}

func (n *NetResponse) GetInstances() []inputs.Instance {
	ret := make([]inputs.Instance, len(n.Instances))
	for i := 0; i < len(n.Instances); i++ {
		m := make(map[string]map[string]string)
		for k, v := range n.Mappings {
			m[k] = v
		}
		for k, v := range n.Instances[i].Mappings {
			m[k] = v
		}
		n.Instances[i].Mappings = m
		labels := make(map[string]string)
		for k, v := range n.GetLabels() {
			labels[k] = v
		}
		for k, v := range n.Instances[i].GetLabels() {
			labels[k] = v
		}
		n.Instances[i].Labels = labels
		ret[i] = n.Instances[i]
	}
	return ret
}

func (ins *Instance) Gather(slist *types.SampleList) {
	if len(ins.Targets) == 0 {
		return
	}

	wg := new(sync.WaitGroup)
	for _, target := range ins.Targets {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			ins.gather(slist, target)
		}(target)
	}
	wg.Wait()
}

func (ins *Instance) gather(slist *types.SampleList, target string) {
	if ins.DebugMod {
		log.Println("D! net_response... target:", target)
	}

	labels := map[string]string{"target": target}
	fields := map[string]interface{}{}
	if m, ok := ins.Mappings[target]; ok {
		for k, v := range m {
			labels[k] = v
		}
	}

	defer func() {
		for field, value := range fields {
			slist.PushFront(types.NewSample(inputName, field, value, labels))
		}
	}()

	var returnTags map[string]string
	var err error

	switch ins.Protocol {
	case "tcp":
		returnTags, fields, err = ins.TCPGather(target)
		if err != nil {
			log.Println("E! failed to gather:", target, "error:", err)
			return
		}
		labels["protocol"] = "tcp"
	case "udp":
		returnTags, fields, err = ins.UDPGather(target)
		if err != nil {
			log.Println("E! failed to gather:", target, "error:", err)
			return
		}
		labels["protocol"] = "udp"
	default:
		log.Println("E! bad protocol, target:", target)
	}

	for k, v := range returnTags {
		labels[k] = v
	}
}

func (ins *Instance) TCPGather(address string) (map[string]string, map[string]interface{}, error) {
	// Prepare returns
	tags := make(map[string]string)
	fields := make(map[string]interface{})

	// Start Timer
	start := time.Now()
	// Connecting
	conn, err := ins.familyPolicy().Dialer(&net.Dialer{Timeout: time.Duration(ins.Timeout)}).Dial("tcp", address)
	// Stop timer
	responseTime := time.Since(start).Seconds()
	// Handle error
	if err != nil {
		if e, ok := err.(net.Error); ok && e.Timeout() {
			fields["result_code"] = Timeout
			fields["response_time"] = -1
		} else {
			fields["result_code"] = ConnectionFailed
			fields["response_time"] = -1
		}
		return tags, fields, nil
	}
	defer conn.Close()

	// Send string if needed
	if ins.Send != "" {
		msg := []byte(ins.Send)
		if _, gerr := conn.Write(msg); gerr != nil {
			return nil, nil, gerr
		}
		// Stop timer
		responseTime = time.Since(start).Seconds()
	}
	// Read string if needed
	if ins.Expect != "" {
		// Set read timeout
		if gerr := conn.SetReadDeadline(time.Now().Add(time.Duration(ins.ReadTimeout))); gerr != nil {
			return nil, nil, gerr
		}
		// Prepare reader
		reader := bufio.NewReader(conn)
		tp := textproto.NewReader(reader)
		// Read
		data, err := tp.ReadLine()
		// Stop timer
		responseTime = time.Since(start).Seconds()
		// Handle error
		if err != nil {
			log.Printf("E! read tcp failed, address: %s, error: %s", address, err)
			fields["result_code"] = ReadFailed
		} else {
			if strings.Contains(data, ins.Expect) {
				fields["result_code"] = Success
			} else {
				fields["result_code"] = StringMismatch
			}
		}
	} else {
		fields["result_code"] = Success
	}
	fields["response_time"] = responseTime
	return tags, fields, nil
}

// UDPGather will execute if there are UDP tests defined in the configuration.
// It will return a map[string]interface{} for fields and a map[string]string for tags
func (ins *Instance) UDPGather(address string) (map[string]string, map[string]interface{}, error) {
	// Prepare returns
	tags := make(map[string]string)
	fields := make(map[string]interface{})

	// Start Timer
	start := time.Now()
	// Resolving
	network := ins.familyPolicy().Network("udp")
	udpAddr, err := net.ResolveUDPAddr(network, address)
	// Handle error
	if err != nil {
		fields["result_code"] = ConnectionFailed
		fields["response_time"] = -1
		// Error encoded in result
		//nolint:nilerr
		return tags, fields, nil
	}
	// Connecting
	conn, err := net.DialUDP(network, nil, udpAddr)
	// Handle error
	if err != nil {
		fields["result_code"] = ConnectionFailed
		fields["response_time"] = -1
		// Error encoded in result
		//nolint:nilerr
		return tags, fields, nil
	}
	defer conn.Close()
	responseTime := time.Since(start).Seconds()
	// Send string
	msg := []byte(ins.Send)
	if _, gerr := conn.Write(msg); gerr != nil {
		return nil, nil, gerr
	}
	// Read string
	// Set read timeout
	if gerr := conn.SetReadDeadline(time.Now().Add(time.Duration(ins.ReadTimeout))); gerr != nil {
		return nil, nil, gerr
	}
	if ins.Expect == "" {
		t := math.Max(float64(time.Duration(ins.ReadTimeout)/time.Second), 3)
		for i := 0; i < int(t); i++ {
			time.Sleep(1 * time.Second)
			_, err = conn.Write(msg)
			if err != nil && ins.DebugMod {
				log.Printf("E! write udp failed, address: %s, error: %s", address, err)
			}
			if err != nil && strings.Contains(err.Error(), "refused") {
				fields["result_code"] = ConnectionFailed
				fields["response_time"] = -1
				return tags, fields, nil
			}
		}
		fields["result_code"] = Success
		fields["response_time"] = time.Since(start).Seconds()
		return tags, fields, nil
	}
	// Read
	buf := make([]byte, 1024)
	_, _, err = conn.ReadFromUDP(buf)
	// Stop timer
	responseTime = time.Since(start).Seconds()
	// Handle error
	if err != nil {
		log.Printf("E! read udp failed, address: %s, error: %s", address, err)
		fields["result_code"] = ReadFailed
		fields["response_time"] = -1
		// Error encoded in result
		//nolint:nilerr
		return tags, fields, nil
	}

	if strings.Contains(string(buf), ins.Expect) {
		fields["result_code"] = Success
	} else {
		fields["result_code"] = StringMismatch
	}

	fields["response_time"] = responseTime

	return tags, fields, nil
}
