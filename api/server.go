package api

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/aop"
	"flashcat.cloud/categraf/pkg/logx"
)

// switchTimeout bounds the wait for requests in progress on a replaced server.
const switchTimeout = 5 * time.Second

// firstRequestGrace bounds the wait for connections accepted just before a
// server stops accepting to deliver their first request. net/http closes such
// connections without a response once shutdown has begun.
const firstRequestGrace = time.Second

var (
	serverMu   sync.Mutex
	server     *endpoint
	serverDown bool

	disableColor sync.Once
)

// Shutdown stops accepting push requests and waits, at most timeout, for the
// requests in progress to finish, so everything acknowledged has been handed
// to the writer before it is closed.
func Shutdown(timeout time.Duration) {
	serverMu.Lock()
	ep := server
	server = nil
	serverDown = true
	serverMu.Unlock()
	if ep == nil {
		return
	}
	ep.stop(timeout, true)
	logx.Info("http server stopped")
}

// Start binds the push API of the active configuration and serves it in the
// background. A listen failure at start-up is fatal, as before.
func Start() {
	commit, _, err := Prepare(nil, config.Config.Load())
	if err != nil {
		panic(err)
	}
	commit()
}

func enabled(c *config.ConfigType) bool {
	return c != nil && c.HTTP != nil && c.HTTP.Enable && !c.TestMode
}

// Prepare builds the push server of next without touching the running one:
// a new address is bound and certificates are loaded here, so a failure
// leaves the current server serving. commit switches to the new server and
// drains the replaced one; abort releases what Prepare acquired. An unchanged
// section keeps the running server and its connections.
func Prepare(_, next *config.ConfigType) (commit, abort func(), err error) {
	noop := func() {}
	serverMu.Lock()
	cur, down := server, serverDown
	serverMu.Unlock()
	if down {
		return noop, noop, nil
	}
	if !enabled(next) {
		if cur == nil {
			return noop, noop, nil
		}
		return func() {
			if take(cur, nil) {
				cur.stop(switchTimeout, true)
				logx.Infof("http server stopped listening on: %v", cur.addr)
			}
		}, noop, nil
	}
	conf := *next.HTTP
	addr := next.Expand(conf.Address)
	if cur != nil && cur.addr == addr && cur.conf == conf {
		return noop, noop, nil
	}
	switch conf.RunMode {
	case "", gin.DebugMode, gin.ReleaseMode, gin.TestMode:
	default:
		return nil, nil, &config.PrepareError{Reason: "invalid http.run_mode"}
	}
	if conf.CertFile != "" && conf.KeyFile != "" {
		if _, err := tls.LoadX509KeyPair(conf.CertFile, conf.KeyFile); err != nil {
			return nil, nil, &config.PrepareError{Reason: "cannot load http.cert_file or http.key_file: " + err.Error()}
		}
	}
	ln, owned := (*sharedListener)(nil), false
	if cur != nil && cur.addr == addr {
		ln = cur.ln
	} else {
		if ln, err = listen(addr); err != nil {
			return nil, nil, &config.PrepareError{Reason: "cannot listen on http.address: " + err.Error()}
		}
		owned = true
	}
	ep := newEndpoint(conf, addr, ln)
	abort = func() {
		if owned {
			_ = ln.Close()
		}
	}
	return func() {
		if !take(cur, ep) {
			abort()
			return
		}
		ep.serve()
		switch {
		case cur == nil:
			logx.Infof("http server listening on: %v", addr)
		case cur.addr != addr:
			logx.Infof("http server listen address changed from %s to %s", cur.addr, addr)
		default:
			logx.Infof("http server rebuilt on: %v", addr)
		}
		if cur != nil {
			cur.stop(switchTimeout, owned)
		}
	}, abort, nil
}

// take replaces the running server if it is still cur and the process is not
// shutting down.
func take(cur, next *endpoint) bool {
	serverMu.Lock()
	defer serverMu.Unlock()
	if serverDown || server != cur {
		return false
	}
	server = next
	return true
}

type endpoint struct {
	addr string
	conf config.HTTP
	ln   *sharedListener
	gate net.Listener
	srv  *http.Server
	done chan struct{}

	// fresh holds the connections that have not delivered a request yet.
	fresh sync.Map
}

func init() {
	// gin prints routes and warnings in debug run mode; keep them in the
	// process log.
	gin.DefaultWriter = logx.NewWriter(logx.Logger(), slog.LevelDebug)
	gin.DefaultErrorWriter = logx.NewWriter(logx.Logger(), slog.LevelError)
}

func newEndpoint(conf config.HTTP, addr string, ln *sharedListener) *endpoint {
	// Both settings are process-wide; avoid rewriting them under live requests.
	if gin.Mode() != conf.RunMode && (conf.RunMode != "" || gin.Mode() != gin.DebugMode) {
		gin.SetMode(conf.RunMode)
	}
	if strings.ToLower(conf.RunMode) == "release" {
		disableColor.Do(aop.DisableConsoleColor)
	}

	r := gin.New()
	r.Use(aop.Recovery())
	// Requests read the section of the server that accepted them, which a
	// reload removing [http] does not take away while it drains.
	own := conf
	r.Use(func(c *gin.Context) { c.Set(settingsKey, &own) })
	if conf.PrintAccess {
		r.Use(aop.Logger())
	}
	configRoutes(r)

	e := &endpoint{
		addr: addr,
		conf: conf,
		ln:   ln,
		gate: ln.gate(),
		done: make(chan struct{}),
		srv: &http.Server{
			Addr:         addr,
			Handler:      r,
			ReadTimeout:  time.Duration(conf.ReadTimeout) * time.Second,
			WriteTimeout: time.Duration(conf.WriteTimeout) * time.Second,
			IdleTimeout:  time.Duration(conf.IdleTimeout) * time.Second,
		},
	}
	e.srv.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			e.fresh.Store(c, struct{}{})
		} else {
			e.fresh.Delete(c)
		}
	}
	return e
}

func (e *endpoint) serve() {
	go func() {
		defer close(e.done)
		var err error
		if e.conf.CertFile != "" && e.conf.KeyFile != "" {
			e.srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			err = e.srv.ServeTLS(e.gate, e.conf.CertFile, e.conf.KeyFile)
		} else {
			err = e.srv.Serve(e.gate)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			logx.Errorf("http server stopped: %v", err)
		}
	}()
}

// stop stops accepting, closing the socket when release is set, and waits at
// most timeout for requests in progress. Connections already accepted get to
// deliver their first request before shutdown begins.
func (e *endpoint) stop(timeout time.Duration, release bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = e.gate.Close()
	if release {
		_ = e.ln.Close()
	}
	select {
	case <-e.done:
	case <-ctx.Done():
	}
	grace, tick := time.NewTimer(firstRequestGrace), time.NewTicker(10*time.Millisecond)
	defer grace.Stop()
	defer tick.Stop()
	for e.pending() {
		select {
		case <-tick.C:
			continue
		case <-grace.C:
		case <-ctx.Done():
		}
		break
	}
	if err := e.srv.Shutdown(ctx); err != nil {
		logx.Warnf("http server shutdown: %v", err)
		_ = e.srv.Close()
	}
}

func (e *endpoint) pending() bool {
	pending := false
	e.fresh.Range(func(any, any) bool {
		pending = true
		return false
	})
	return pending
}

// sharedListener accepts on one socket for successive servers, so rebuilding
// a server on the same address never closes the socket.
type sharedListener struct {
	net.Listener
	accepted chan accepted
	closing  chan struct{}
	exited   chan struct{}
	once     sync.Once
}

type accepted struct {
	conn net.Conn
	err  error
}

func listen(addr string) (*sharedListener, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &sharedListener{
		Listener: l,
		accepted: make(chan accepted),
		closing:  make(chan struct{}),
		exited:   make(chan struct{}),
	}
	go s.run()
	return s, nil
}

func (s *sharedListener) run() {
	defer close(s.exited)
	for {
		conn, err := s.Accept()
		select {
		case s.accepted <- accepted{conn, err}:
		case <-s.closing:
			if conn != nil {
				_ = conn.Close()
			}
			return
		}
		var temp interface{ Temporary() bool }
		if err != nil && (!errors.As(err, &temp) || !temp.Temporary()) {
			return
		}
	}
}

func (s *sharedListener) Close() error {
	s.once.Do(func() { close(s.closing) })
	return s.Listener.Close()
}

// gate returns the listener of one server. Closing it stops that server from
// accepting without closing the socket.
func (s *sharedListener) gate() net.Listener {
	return &gate{s: s, closed: make(chan struct{})}
}

type gate struct {
	s      *sharedListener
	closed chan struct{}
	once   sync.Once
}

func (g *gate) Accept() (net.Conn, error) {
	select {
	case <-g.closed:
		return nil, net.ErrClosed
	default:
	}
	select {
	case a := <-g.s.accepted:
		return a.conn, a.err
	case <-g.closed:
		return nil, net.ErrClosed
	case <-g.s.exited:
		return nil, net.ErrClosed
	}
}

func (g *gate) Close() error {
	g.once.Do(func() { close(g.closed) })
	return nil
}

func (g *gate) Addr() net.Addr { return g.s.Addr() }

const settingsKey = "categraf.http"

// settings returns the [http] section of the server handling the request.
func settings(c *gin.Context) *config.HTTP {
	if v, ok := c.Get(settingsKey); ok {
		return v.(*config.HTTP)
	}
	return &config.HTTP{}
}

func configRoutes(r *gin.Engine) {
	r.GET("/ping", func(c *gin.Context) {
		c.String(200, "pong")
	})

	g := r.Group("/api/push")
	g.POST("/opentsdb", openTSDB)
	g.POST("/openfalcon", openFalcon)
	g.POST("/remotewrite", remoteWrite)

	// pushgateway
	g.POST("/pushgateway", pushgateway)
	g.PUT("/pushgateway/metrics/:jobtype/:job", pushgateway)
	g.POST("/pushgateway/metrics/:jobtype/:job", pushgateway)
	g.PUT("/pushgateway/metrics/:jobtype/:job/*labels", pushgateway)
	g.POST("/pushgateway/metrics/:jobtype/:job/*labels", pushgateway)
}
