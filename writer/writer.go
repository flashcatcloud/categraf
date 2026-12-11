package writer

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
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
	cli, err := api.NewClient(api.Config{
		Address:      opt.Url,
		RoundTripper: tr,
	})

	if err != nil {
		return Writer{}, err
	}

	return Writer{
		Opts:   opt,
		Client: cli,
	}, nil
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
		if w.Opts.Headers[i] == "Host" {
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
