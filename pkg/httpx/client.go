// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package httpx

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
)

// ResetClient wraps (http.Client).Do and resets the underlying connections at the
// configured interval
type ResetClient struct {
	httpClientFactory func() *http.Client
	resetInterval     time.Duration

	mu         sync.RWMutex
	httpClient *http.Client
	lastReset  time.Time
}

// NewResetClient returns an initialized Client resetting connections at the passed resetInterval ("0"
// means that no reset is performed).
// The underlying http.Client used will be created using the passed http client factory.
func NewResetClient(resetInterval time.Duration, httpClientFactory func() *http.Client) *ResetClient {
	return &ResetClient{
		httpClientFactory: httpClientFactory,
		resetInterval:     resetInterval,
		httpClient:        httpClientFactory(),
		lastReset:         time.Now(),
	}
}

// Do wraps (http.Client).Do. Thread safe.
func (c *ResetClient) Do(req *http.Request) (*http.Response, error) {
	c.checkReset()

	c.mu.RLock()
	httpClient := c.httpClient
	c.mu.RUnlock()

	return httpClient.Do(req)
}

// checkReset checks whether a client reset should be performed, and performs it
// if so
func (c *ResetClient) checkReset() {
	if c.resetInterval == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.lastReset) < c.resetInterval {
		return
	}

	logx.Warn("Resetting HTTP client's connections")
	c.lastReset = time.Now()
	// Close idle connections on underlying client. Safe to do while other goroutines use the client.
	// This is a best effort: if other goroutine(s) are currently using the client,
	// the related open connection(s) will remain open until the client is GC'ed
	c.httpClient.CloseIdleConnections()
	c.httpClient = c.httpClientFactory()
}

type Option func(client *http.Client)

func Timeout(timeout time.Duration) Option {
	return func(client *http.Client) {
		client.Timeout = timeout
	}
}

func TlsConfig(tlsCfg *tls.Config) Option {
	return func(client *http.Client) {
		client.Transport.(*http.Transport).TLSClientConfig = tlsCfg
	}
}

func Proxy(proxy func(r *http.Request) (*url.URL, error)) Option {
	return func(client *http.Client) {
		client.Transport.(*http.Transport).Proxy = proxy
	}
}

func NetDialer(dialer *net.Dialer) Option {
	return func(client *http.Client) {
		client.Transport.(*http.Transport).DialContext = netx.DialContextFromEnv(dialer)
	}
}

// NetDialerWithPolicy installs dialer with a resolved address-family policy.
func NetDialerWithPolicy(dialer *net.Dialer, policy netx.FamilyPolicy) Option {
	return func(client *http.Client) {
		client.Transport.(*http.Transport).DialContext = policy.DialContext(dialer)
	}
}

func FollowRedirects(followRedirects bool) Option {
	return func(client *http.Client) {
		if !followRedirects {
			client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			}
		}
	}
}

func DisableKeepAlives(disableKeepAlives bool) Option {
	return func(client *http.Client) {
		client.Transport.(*http.Transport).DisableKeepAlives = disableKeepAlives
	}
}

func CreateHTTPClient(opts ...Option) *http.Client {
	client := &http.Client{
		Transport: &http.Transport{},
	}
	for _, opt := range opts {
		opt(client)
	}
	return netx.HTTPClientFromEnv(client)
}

// CreateHTTPClientWithPolicy is CreateHTTPClient for a resolved policy. Use
// NetDialerWithPolicy rather than NetDialer for a custom dialer.
func CreateHTTPClientWithPolicy(policy netx.FamilyPolicy, opts ...Option) *http.Client {
	client := &http.Client{
		Transport: &http.Transport{},
	}
	for _, opt := range opts {
		opt(client)
	}
	return policy.HTTPClient(client)
}
