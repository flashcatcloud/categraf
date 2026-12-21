//go:build !no_ibex

package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/rpc"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ugorji/go/codec"

	"flashcat.cloud/categraf/ibex/types"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
)

var (
	cliMu sync.RWMutex
	cli   *rpcClient
)

type rpcClient struct {
	client      *rpc.Client
	callTimeout time.Duration
}

func (c *rpcClient) Call(method string, args interface{}, reply interface{}, callTimeout ...time.Duration) error {
	timeout := c.callTimeout
	if len(callTimeout) > 0 {
		timeout = callTimeout[0]
	}
	call := c.client.Go(method, args, reply, make(chan *rpc.Call, 1))
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-timer.C:
		return fmt.Errorf("timeout")
	case completed := <-call.Done:
		return completed.Error
	}
}

func (c *rpcClient) Close() error {
	return c.client.Close()
}

// Settings are the servers and address family applied by the running ibex
// agent. A reload publishes its candidate snapshot before ibex applies it, so
// connections never read the snapshot directly.
type Settings struct {
	Servers []string
	Family  netx.FamilyPolicy
}

var settings atomic.Pointer[Settings]

// Configure sets what the next connection uses and closes the current one
// when that changes. nil disables calls until the next Configure.
func Configure(s *Settings) {
	prev := settings.Swap(s)
	if prev == nil || s == nil || !slices.Equal(prev.Servers, s.Servers) || prev.Family != s.Family {
		CloseCli()
	}
}

// handshakeTimeout bounds dialing and the Ping of each server, so a server
// that accepts but never answers cannot hold the connection lock.
const handshakeTimeout = 5 * time.Second

func connect(ctx context.Context, s *Settings) *rpcClient {
	// detect the fastest server
	var (
		address  string
		client   *rpc.Client
		duration int64 = math.MaxInt64
	)

	// auto close other slow server
	acm := make(map[string]*rpc.Client)

	for _, addr := range s.Servers {
		if ctx.Err() != nil {
			break
		}
		begin := time.Now()
		conn, err := s.Family.Dialer(&net.Dialer{Timeout: handshakeTimeout}).DialContext(ctx, "tcp", addr)
		if err != nil {
			logx.Warnf("dial %s fail: %s", addr, err)
			continue
		}

		var bufConn = struct {
			io.Closer
			*bufio.Reader
			*bufio.Writer
		}{conn, bufio.NewReader(conn), bufio.NewWriter(conn)}

		var mh codec.MsgpackHandle
		mh.MapType = reflect.TypeOf(map[string]interface{}(nil))

		rpcCodec := codec.MsgpackSpecRpc.ClientCodec(bufConn, &mh)
		c := rpc.NewClientWithCodec(rpcCodec)

		acm[addr] = c

		_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
		cancelled := context.AfterFunc(ctx, func() { _ = conn.Close() })
		var out string
		err = c.Call("Server.Ping", "", &out)
		cancelled()
		if err != nil {
			logx.Warnf("ping %s fail: %s", addr, err)
			continue
		}
		_ = conn.SetDeadline(time.Time{})
		use := time.Since(begin).Nanoseconds()

		if use < duration {
			address = addr
			client = c
			duration = use
		}
	}

	if address == "" {
		for _, c := range acm {
			_ = c.Close()
		}
		logx.Error("no job server found")
		return nil
	}

	logx.Infof("choose server: %s, duration: %dms", address, duration/1000000)

	for addr, c := range acm {
		if addr == address {
			continue
		}
		c.Close()
	}

	return &rpcClient{client: client, callTimeout: 5 * time.Second}
}

// ErrDisabled is returned while ibex is not running.
var ErrDisabled = errors.New("ibex is disabled")

// Call serializes client initialization and keeps CloseCli from closing the
// selected connection while an RPC is in flight. net/rpc.Client itself permits
// concurrent calls, so established connections use a shared read lock.
func Call(method string, args interface{}, reply interface{}, callTimeout ...time.Duration) error {
	return CallContext(context.Background(), method, args, reply, callTimeout...)
}

// CallContext is Call that stops waiting for a server when ctx is done or
// ibex has stopped.
func CallContext(ctx context.Context, method string, args interface{}, reply interface{}, callTimeout ...time.Duration) error {
	for {
		cliMu.RLock()
		c := cli
		if c != nil {
			err := c.Call(method, args, reply, callTimeout...)
			cliMu.RUnlock()
			return err
		}
		cliMu.RUnlock()

		s := settings.Load()
		if s == nil {
			return ErrDisabled
		}
		cliMu.Lock()
		if cli == nil && settings.Load() == s {
			cli = connect(ctx, s)
		}
		connected := cli != nil
		cliMu.Unlock()
		if connected {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second * 10):
		}
	}
}

// CloseCli 关闭客户端连接
func CloseCli() {
	cliMu.Lock()
	defer cliMu.Unlock()
	if cli != nil {
		_ = cli.Close()
		cli = nil
	}
}

// Meta 从Server端获取任务元信息
func Meta(id int64) (script string, args string, account string, stdin string, err error) {
	var resp types.TaskMetaResponse
	err = Call("Server.GetTaskMeta", id, &resp)
	if err != nil {
		logx.Errorf("rpc call Server.GetTaskMeta: %v", err)
		CloseCli()
		return
	}

	if resp.Message != "" {
		logx.Errorf("rpc call Server.GetTaskMeta: %v", resp.Message)
		err = fmt.Errorf("%s", resp.Message)
		return
	}

	script = resp.Script
	args = resp.Args
	account = resp.Account
	stdin = resp.Stdin

	return
}
