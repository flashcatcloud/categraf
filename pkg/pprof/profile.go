package pprof

import (
	"fmt"
	"net"
	"net/http"
	"sync/atomic"

	"flashcat.cloud/categraf/pkg/logx"
)

var (
	pprof uint32
	addr  string
)

func Go() {

	if !atomic.CompareAndSwapUint32(&pprof, 0, 1) {
		logx.Infof("pprofile already started, %v", addr)
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		logx.Errorf("%v", err)
		return
	}
	addr = fmt.Sprintf("http://127.0.0.1:%d/debug/pprof", listener.Addr().(*net.TCPAddr).Port)
	logx.Infof("pprof started at %s", addr)

	err = http.Serve(listener, nil)
	if err != nil {
		logx.Errorf("%v", err)
		return
	}
}
