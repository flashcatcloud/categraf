package writer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/api"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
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
		Proxy:                 http.ProxyFromEnvironment,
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
		Address: opt.Url,
		RoundTripper: config.NewFamilyTransport(config.ModuleAgentWriter, tr, &net.Dialer{
			Timeout: time.Duration(opt.DialTimeout) * time.Millisecond,
		}),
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

// issuerKeyID identifies the key that signed the client certificate, because
// two independent CAs may share a name. In order of preference: the public
// key of the issuer certificate when the cert file carries the chain, the
// certificate's own key when it is self-signed, its Authority Key Identifier.
// Without any of them the certificate itself is used, so a new certificate
// gets a new queue instead of possibly reusing another CA's backlog.
func issuerKeyID(cert tls.Certificate, leaf *x509.Certificate) string {
	for _, der := range cert.Certificate[1:] {
		ca, err := x509.ParseCertificate(der)
		if err != nil {
			continue
		}
		if leaf.CheckSignatureFrom(ca) == nil {
			sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
			return "spki:" + hex.EncodeToString(sum[:])
		}
	}
	if bytes.Equal(leaf.RawIssuer, leaf.RawSubject) &&
		leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil {
		sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
		return "spki:" + hex.EncodeToString(sum[:])
	}
	if len(leaf.AuthorityKeyId) > 0 {
		return "aki:" + hex.EncodeToString(leaf.AuthorityKeyId)
	}
	sum := sha256.Sum256(leaf.Raw)
	return "cert:" + hex.EncodeToString(sum[:])
}

// tlsIdentity returns a stable description of who the writer is over TLS. It
// uses the subject, issuer, issuer key (see issuerKeyID) and SANs of the
// client certificate rather than its bytes, so renewing a certificate for the
// same identity from the same CA keeps the queue, while a certificate for
// another identity or from another CA moves it.
//
// Every value is written as "tag" plus a length prefix, and each SAN type has
// its own tag, so a DNS name and an IP address with the same text, or values
// containing separators, never encode the same way.
func tlsIdentity(c *tls.Config) (string, error) {
	if c == nil {
		return "", nil
	}
	var b strings.Builder
	put := func(tag, v string) {
		b.WriteString(tag)
		b.WriteByte(' ')
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
		b.WriteByte(';')
	}
	putAll := func(tag string, vs []string) {
		vs = append([]string(nil), vs...)
		sort.Strings(vs)
		for _, v := range vs {
			put(tag, v)
		}
	}
	if c.ServerName != "" {
		put("sni", c.ServerName)
	}
	if len(c.Certificates) > 0 && len(c.Certificates[0].Certificate) > 0 {
		leaf, err := x509.ParseCertificate(c.Certificates[0].Certificate[0])
		if err != nil {
			return "", fmt.Errorf("parse client certificate: %w", err)
		}
		put("subject", hex.EncodeToString(leaf.RawSubject))
		put("issuer", hex.EncodeToString(leaf.RawIssuer))
		put("issuer-key", issuerKeyID(c.Certificates[0], leaf))
		putAll("san-dns", leaf.DNSNames)
		putAll("san-email", leaf.EmailAddresses)
		ips := make([]string, 0, len(leaf.IPAddresses))
		for _, ip := range leaf.IPAddresses {
			ips = append(ips, hex.EncodeToString(ip.To16()))
		}
		putAll("san-ip", ips)
		uris := make([]string, 0, len(leaf.URIs))
		for _, u := range leaf.URIs {
			uris = append(uris, u.String())
		}
		putAll("san-uri", uris)
	}
	return b.String(), nil
}

func (w Writer) Write(items []prompb.TimeSeries) {
	_ = w.write(context.Background(), items)
}

func (w Writer) write(ctx context.Context, items []prompb.TimeSeries) error {
	if len(items) == 0 {
		return nil
	}
	req := prompb.WriteRequest{Timeseries: items}
	data, err := req.Marshal()
	if err == nil {
		err = w.postCtx(ctx, snappy.Encode(nil, data), false)
	}
	if err != nil {
		logx.Warnf("writer %s: %s", writerLabel(w.Opts.Url), describeSendErr(err, writerSecrets(w.Opts.Url, w.Opts)))
	}
	return err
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
			logx.Warnf("create remote write request got error: %v", err)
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
			logx.Warnf("push data with remote write request got error: %v response body: %v", err, string(body))
		}
		return err
	}

	if resp.StatusCode >= 400 {
		return &statusError{code: resp.StatusCode, body: string(body)}
	}

	return nil
}
