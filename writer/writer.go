package writer

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/api"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/netx"
)

type Writer struct {
	Opts   config.WriterOption
	Client api.Client

	// tlsIdentity describes the client identity presented over TLS (client
	// certificate subject, issuer and SANs, and the SNI server name). It is
	// part of the queue identity because a receiver may pick the tenant
	// from the client certificate.
	tlsIdentity string
}

// newWriter creates a new Writer from config.WriterOption
func newWriter(opt config.WriterOption) (Writer, error) {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: netx.DialContextFromEnv(&net.Dialer{
			Timeout: time.Duration(opt.DialTimeout) * time.Millisecond,
		}),
		ResponseHeaderTimeout: time.Duration(opt.Timeout) * time.Millisecond,
		MaxIdleConnsPerHost:   opt.MaxIdleConnsPerHost,
	}
	if opt.UseTLS || strings.HasPrefix(opt.Url, "https") {
		opt.UseTLS = true
		tlsConfig, err := opt.TLSConfig()
		if err != nil {
			return Writer{}, err
		}
		tr.TLSClientConfig = tlsConfig
	}
	tlsID, err := tlsIdentity(tr.TLSClientConfig)
	if err != nil {
		return Writer{}, err
	}
	cli, err := api.NewClient(api.Config{
		Address:      opt.Url,
		RoundTripper: tr,
	})

	if err != nil {
		return Writer{}, err
	}

	return Writer{
		Opts:        opt,
		Client:      cli,
		tlsIdentity: tlsID,
	}, nil
}

// tlsIdentity returns a stable description of who the writer is over TLS. It
// uses the subject, issuer and SANs of the client certificate rather than its
// bytes, so renewing a certificate for the same identity keeps the queue,
// while a certificate for another identity moves it.
func tlsIdentity(c *tls.Config) (string, error) {
	if c == nil {
		return "", nil
	}
	var parts []string
	if c.ServerName != "" {
		parts = append(parts, "sni="+c.ServerName)
	}
	if len(c.Certificates) > 0 && len(c.Certificates[0].Certificate) > 0 {
		leaf, err := x509.ParseCertificate(c.Certificates[0].Certificate[0])
		if err != nil {
			return "", fmt.Errorf("parse client certificate: %w", err)
		}
		sans := append([]string(nil), leaf.DNSNames...)
		sans = append(sans, leaf.EmailAddresses...)
		for _, ip := range leaf.IPAddresses {
			sans = append(sans, ip.String())
		}
		for _, u := range leaf.URIs {
			sans = append(sans, u.String())
		}
		sort.Strings(sans)
		parts = append(parts,
			"subject="+hex.EncodeToString(leaf.RawSubject),
			"issuer="+hex.EncodeToString(leaf.RawIssuer),
			"san="+strings.Join(sans, ","))
	}
	return strings.Join(parts, "\x00"), nil
}

func (w Writer) Write(items []prompb.TimeSeries) {
	if len(items) == 0 {
		return
	}

	req := &prompb.WriteRequest{
		Timeseries: items,
	}

	data, err := proto.Marshal(req)
	if err != nil {
		log.Println("W! marshal prom data to proto got error:", err, "data:", items)
		return
	}

	if err := w.post(snappy.Encode(nil, data)); err != nil {
		log.Println("W! post to", w.Opts.Url, "got error:", err)
		log.Println("W! example timeseries:", items[0].String())
	}
}

func (w Writer) post(req []byte) error {
	return w.postCtx(context.Background(), req, true)
}

// statusError is returned by postCtx when the remote answers with a status
// code >= 400.
type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("push data with remote write request got status code: %v, response body: %s", e.code, e.body)
}

// postCtx sends one snappy encoded remote write request. verbose keeps the
// historical per-request error logs; the persistent queue logs on its own.
func (w Writer) postCtx(ctx context.Context, req []byte, verbose bool) error {
	httpReq, err := http.NewRequestWithContext(ctx, "POST", w.Opts.Url, bytes.NewReader(req))
	if err != nil {
		if verbose {
			log.Println("W! create remote write request got error:", err)
		}
		return err
	}

	httpReq.Header.Add("Content-Encoding", "snappy")
	httpReq.Header.Set("Content-Type", "application/x-protobuf")
	httpReq.Header.Set("User-Agent", "categraf")
	httpReq.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")

	for i := 0; i < len(w.Opts.Headers); i += 2 {
		httpReq.Header.Add(w.Opts.Headers[i], w.Opts.Headers[i+1])
		// net/http ignores a "Host" entry in Header, so match the name the
		// same way the queue identity does.
		if strings.EqualFold(strings.TrimSpace(w.Opts.Headers[i]), "Host") {
			httpReq.Host = w.Opts.Headers[i+1]
		}
	}

	if w.Opts.BasicAuthUser != "" {
		httpReq.SetBasicAuth(w.Opts.BasicAuthUser, w.Opts.BasicAuthPass)
	}

	resp, body, err := w.Client.Do(ctx, httpReq)
	if err != nil && !verbose && resp != nil && resp.StatusCode >= 400 {
		// The status line arrived but reading the body failed (e.g. it is
		// shorter than Content-Length). The status decides whether the
		// persistent queue retries, so a 400 is not retried forever.
		return &statusError{code: resp.StatusCode, body: string(body)}
	}
	if err != nil {
		if verbose {
			log.Println("W! push data with remote write request got error:", err, "response body:", string(body))
		}
		return err
	}

	if resp.StatusCode >= 400 {
		return &statusError{code: resp.StatusCode, body: string(body)}
	}

	return nil
}
