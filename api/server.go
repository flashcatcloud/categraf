package api

import (
	"context"
	"crypto/tls"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/aop"
)

var (
	serverMu   sync.Mutex
	server     *http.Server
	serverDown bool
)

// Shutdown stops accepting push requests and waits, at most timeout, for the
// requests in progress to finish, so everything acknowledged has been handed
// to the writer before it is closed.
func Shutdown(timeout time.Duration) {
	serverMu.Lock()
	srv := server
	serverDown = true
	serverMu.Unlock()
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Println("W! http server shutdown:", err)
		_ = srv.Close()
		return
	}
	log.Println("I! http server stopped")
}

func Start() {
	snapshot := config.Config.Load()
	if snapshot == nil ||
		snapshot.HTTP == nil ||
		!snapshot.HTTP.Enable {
		return
	}
	// test mode 不开启
	if snapshot.TestMode {
		return
	}

	conf := snapshot.HTTP

	gin.SetMode(conf.RunMode)

	if strings.ToLower(conf.RunMode) == "release" {
		aop.DisableConsoleColor()
	}

	r := gin.New()
	r.Use(aop.Recovery())

	if conf.PrintAccess {
		r.Use(aop.Logger())
	}

	configRoutes(r)

	addr := snapshot.Expand(conf.Address)
	srv := &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  time.Duration(conf.ReadTimeout) * time.Second,
		WriteTimeout: time.Duration(conf.WriteTimeout) * time.Second,
		IdleTimeout:  time.Duration(conf.IdleTimeout) * time.Second,
	}

	serverMu.Lock()
	if serverDown {
		serverMu.Unlock()
		return
	}
	server = srv
	serverMu.Unlock()

	log.Println("I! http server listening on:", addr)

	var err error
	if conf.CertFile != "" && conf.KeyFile != "" {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		err = srv.ListenAndServeTLS(conf.CertFile, conf.KeyFile)
	} else {
		err = srv.ListenAndServe()
	}

	if err != nil && err != http.ErrServerClosed {
		panic(err)
	}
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
