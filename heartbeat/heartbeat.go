package heartbeat

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	osExec "os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	keyset "flashcat.cloud/categraf/set/key"

	cpuUtil "github.com/shirou/gopsutil/v4/cpu"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs/system"
	"flashcat.cloud/categraf/pkg/cmdx"
)

const collinterval = 3

type (
	HeartbeatResponse struct {
		Data UpdateInfo `json:"dat"`
		Msg  string     `json:"err"`
	}
	UpdateInfo struct {
		NewVersion string `json:"new_version"`
		UpdateURL  string `json:"download_url"`
	}
)

// Worker binds a client and its credentials to a single configuration.
// The agent serializes Start and Stop, including across reloads.
type Worker struct {
	conf   *config.HeartbeatConfig
	client *http.Client
	cancel context.CancelFunc
	done   chan struct{}
}

func Prepare(conf *config.HeartbeatConfig) (*Worker, error) {
	if conf == nil || !conf.Enable {
		return nil, nil
	}
	client, err := newHTTPClient(*conf)
	if err != nil {
		return nil, err
	}
	return &Worker{conf: conf, client: client}, nil
}

func (w *Worker) Start() {
	if w == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		defer w.client.CloseIdleConnections()
		ps := system.NewSystemPS()
		delay := time.Duration(max(4, w.conf.Interval)-collinterval) * time.Second
		for ctx.Err() == nil {
			w.work(ctx, ps)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
}

func (w *Worker) Stop() {
	if w != nil && w.cancel != nil {
		w.cancel()
		<-w.done
	}
}

func newHTTPClient(h config.HeartbeatConfig) (*http.Client, error) {
	proxy, err := h.Proxy()
	if err != nil {
		// The parse error quotes the proxy URL, which can carry credentials.
		return nil, errors.New("invalid http_proxy")
	}

	timeout := time.Duration(h.Timeout) * time.Millisecond

	trans := &http.Transport{
		Proxy:                 proxy,
		ResponseHeaderTimeout: timeout,
		MaxIdleConnsPerHost:   h.MaxIdleConnsPerHost,
	}

	if strings.HasPrefix(h.Url, "https:") {
		h.UseTLS = true
		tlsCfg, err := h.TLSConfig()
		if err != nil {
			// These errors name files and settings, never their contents.
			return nil, fmt.Errorf("cannot load tls settings: %w", err)
		}

		trans.TLSClientConfig = tlsCfg
	}

	client := &http.Client{
		Transport: config.NewFamilyTransport(config.ModuleAgentHeartbeat, trans, &net.Dialer{
			Timeout: time.Duration(h.DialTimeout) * time.Millisecond,
		}),
		Timeout: timeout,
	}

	return client, nil
}

func version() string {
	components := strings.Split(config.Version, "-")
	switch len(components) {
	case 2:
		return components[0]
	case 3, 4:
		return components[0] + "-" + components[1]
	}
	return config.Version
}

func debug() bool {
	return config.Config.Load().DebugMode && strings.Contains(config.Config.Load().InputFilters, keyset.HeartbeatAgent)
}

func (w *Worker) work(ctx context.Context, ps *system.SystemPS) {
	snapshot := config.Config.Load()
	cpuUsagePercent := cpuUsage(ctx, ps)
	if ctx.Err() != nil {
		return
	}
	hostname := snapshot.GetHostname()
	memUsagePercent := memUsage(ps)

	shortVersion := version()
	hostIP := snapshot.GetHostIP()
	data := map[string]interface{}{
		"agent_version": shortVersion,
		"os":            runtime.GOOS,
		"arch":          runtime.GOARCH,
		"hostname":      hostname,
		"cpu_num":       runtime.NumCPU(),
		"cpu_util":      cpuUsagePercent,
		"mem_util":      memUsagePercent,
		"global_labels": snapshot.GlobalLabels(),
		"host_ip":       hostIP,
	}

	if ext, err := collectSystemInfo(); err == nil {
		data["extend_info"] = ext
		if cpuInfo, ok := ext.CPU.(map[string]string); ok {
			cpuNum := cpuInfo["cpu_logical_processors"]
			if num, err := strconv.Atoi(cpuNum); err == nil {
				data["cpu_num"] = num
			}
		}
	} else {
		log.Println("E! failed to collect system info:", err)
	}

	data["unixtime"] = time.Now().UnixMilli()
	bs, err := json.Marshal(data)
	if err != nil {
		log.Println("E! failed to marshal heartbeat request:", err)
		return
	}

	var buf bytes.Buffer
	g := gzip.NewWriter(&buf)
	if _, err = g.Write(bs); err != nil {
		log.Println("E! failed to write gzip buffer:", err)
	}

	if err = g.Close(); err != nil {
		log.Println("E! failed to close gzip buffer:", err)
		return
	}
	if debug() {
		log.Printf("D! heartbeat request: %s", string(bs))
	}

	req, err := http.NewRequestWithContext(ctx, "POST", w.conf.Url, &buf)
	if err != nil {
		log.Println("E! failed to create heartbeat request")
		return
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "categraf/"+hostIP)

	for i := 0; i < len(w.conf.Headers); i += 2 {
		req.Header.Add(w.conf.Headers[i], w.conf.Headers[i+1])
		if w.conf.Headers[i] == "Host" {
			req.Host = w.conf.Headers[i+1]
		}
	}

	if w.conf.BasicAuthPass != "" {
		req.SetBasicAuth(w.conf.BasicAuthUser, w.conf.BasicAuthPass)
	}

	res, err := w.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Println("E! heartbeat request failed:", requestFailure(err))
		}
		return
	}

	defer res.Body.Close()
	bs, err = io.ReadAll(res.Body)
	if err != nil {
		log.Println("E! failed to read heartbeat response body:", err, " status code:", res.StatusCode)
		return
	}

	if res.StatusCode/100 != 2 {
		log.Println("E! heartbeat status code:", res.StatusCode)
		return
	}

	if debug() {
		log.Println("D! heartbeat status code:", res.StatusCode)
	}

	hr := HeartbeatResponse{}
	err = json.Unmarshal(bs, &hr)
	if err != nil {
		log.Println("W! failed to unmarshal heartbeat response")
		return
	}
	if len(hr.Data.NewVersion) != 0 && len(hr.Data.UpdateURL) != 0 && hr.Data.NewVersion != shortVersion && hr.Data.NewVersion != config.Version {
		runUpdate(ctx, func() { update(hr.Data.UpdateURL) })
	}
}

// An upgrade belongs to the process. Retiring a worker stops waiting for
// it, but a replacement worker must not launch a concurrent upgrade.
var updateMu sync.Mutex

func runUpdate(ctx context.Context, run func()) {
	if ctx.Err() != nil || !updateMu.TryLock() {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer updateMu.Unlock()
		run()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func update(url string) {
	exe, err := os.Executable()
	if err != nil {
		log.Println("E! failed to get current executable:", err)
		return
	}
	cmd := osExec.Command(exe, "-update", "-update_url", url)
	err, timeout := cmdx.RunTimeout(cmd, 300*time.Second)
	switch {
	case timeout:
		log.Print("E! heartbeat update timeout")
	case err != nil:
		// stderr and command arguments can contain the signed download URL.
		var exit *osExec.ExitError
		if errors.As(err, &exit) {
			log.Printf("E! failed to update categraf: exit code %d", exit.ExitCode())
		} else {
			log.Printf("E! failed to start categraf update: %T", err)
		}
	default:
		log.Printf("updated categraf(%s) successfully", version())
	}
}

// Classify transport errors without logging URLs, credentials or server text.
func requestFailure(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var netErr net.Error
	var op *net.OpError
	switch {
	case errors.As(err, &op) && op.Op == "proxyconnect":
		return "proxy connection failed"
	case errors.Is(err, syscall.ENETUNREACH):
		return "network unreachable"
	case errors.Is(err, syscall.EHOSTUNREACH):
		return "host unreachable"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset"
	case errors.As(err, &dns):
		return "DNS lookup failed"
	case errors.As(err, &cert), errors.As(err, &record):
		return "TLS handshake failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	default:
		return "transport error"
	}
}

func memUsage(ps *system.SystemPS) float64 {
	vm, err := ps.VMStat()
	if err != nil {
		log.Println("E! failed to get vmstat:", err)
		return 0
	}

	return vm.UsedPercent
}

func cpuUsage(ctx context.Context, ps system.PS) float64 {
	var (
		lastTotal  float64
		lastActive float64
		total      float64
		active     float64
	)

	// first
	times, err := ps.CPUTimes(false, true)
	if err != nil {
		log.Println("E! failed to collect cpu_util:", err)
		return 0
	}

	for _, cts := range times {
		lastTotal = totalCPUTime(cts)
		lastActive = activeCPUTime(cts)
		break
	}

	// sleep
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(time.Second * collinterval):
	}

	// sencond
	times, err = ps.CPUTimes(false, true)
	if err != nil {
		log.Println("E! failed to collect cpu_util:", err)
		return 0
	}

	for _, cts := range times {
		total = totalCPUTime(cts)
		active = activeCPUTime(cts)
		break
	}

	// compute
	totalDelta := total - lastTotal
	if totalDelta < 0 {
		log.Println("W! current total CPU time is less than previous total CPU time")
		return 0
	}

	if totalDelta == 0 {
		return 0
	}

	return 100 * (active - lastActive) / totalDelta
}

func totalCPUTime(t cpuUtil.TimesStat) float64 {
	return system.TotalCPUTime(t)
}

func activeCPUTime(t cpuUtil.TimesStat) float64 {
	active := totalCPUTime(t) - t.Idle
	return active
}
