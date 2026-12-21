package writer

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/writer/persistqueue"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey

	noAKI bool // issue certificates without Authority Key Identifier
	chain bool // append the CA certificate to the cert file
}

var serial int64

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert: cert, key: key}
}

// issue writes a client certificate for cn (with a fresh key and serial)
// to certPath/keyPath.
func (ca *testCA) issue(t *testing.T, cn, certPath, keyPath string) {
	t.Helper()
	ca.issueWith(t, cn, certPath, keyPath, func(c *x509.Certificate) {
		c.DNSNames = []string{cn + ".clients.example"}
	})
}

// issueWith is issue with SANs set by sans.
func (ca *testCA) issueWith(t *testing.T, cn, certPath, keyPath string, sans func(*x509.Certificate)) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	sans(tmpl)
	parent := ca.cert
	if ca.noAKI {
		cp := *ca.cert
		cp.SubjectKeyId = nil
		parent = &cp
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	if leaf, _ := x509.ParseCertificate(der); ca.noAKI != (len(leaf.AuthorityKeyId) == 0) {
		t.Fatalf("unexpected AuthorityKeyId %x", leaf.AuthorityKeyId)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if ca.chain {
		certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})...)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tlsIDOf(t *testing.T, certPath, keyPath, serverName string) string {
	t.Helper()
	opt := config.WriterOption{Url: "https://127.0.0.1:1/write"}
	opt.TLSCert, opt.TLSKey, opt.ServerName, opt.InsecureSkipVerify = certPath, keyPath, serverName, true
	w, err := newWriter(opt)
	if err != nil {
		t.Fatal(err)
	}
	return w.tlsIdentity
}

func TestTLSIdentity(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t)
	crt, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")

	ca.issue(t, "tenant-a", crt, key)
	a := tlsIDOf(t, crt, key, "")
	ca.issue(t, "tenant-a", crt, key) // renewed: new key and serial, same identity
	renewed := tlsIDOf(t, crt, key, "")
	ca.issue(t, "tenant-b", crt, key)
	b := tlsIDOf(t, crt, key, "")
	sni := tlsIDOf(t, crt, key, "tenant-b.example")

	if a == "" || a != renewed {
		t.Errorf("renewing the certificate of the same identity changed the identity")
	}
	if a == b || b == sni {
		t.Errorf("a different certificate subject or SNI name must change the identity")
	}
	const u = "https://127.0.0.1:1/write"
	if queueDirName(u, config.WriterOption{}, a) == queueDirName(u, config.WriterOption{}, b) {
		t.Error("client certificate identity is not part of the queue dir")
	}

	// plain http and https without client certificate keep the url-only dir
	if w, err := newWriter(config.WriterOption{Url: "https://127.0.0.1:1/write"}); err != nil || w.tlsIdentity != "" {
		t.Fatalf("https without client cert: %q %v", w.tlsIdentity, err)
	}
}

// Certificates with the same subject, issuer and SAN text but a different SAN
// type, or a different split of SAN values, are different identities.
func TestTLSIdentitySANTypesAndBoundaries(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t)
	crt, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	mustURL := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	cases := []struct {
		name string
		sans func(*x509.Certificate)
	}{
		{"dns 10.0.0.1", func(c *x509.Certificate) { c.DNSNames = []string{"10.0.0.1"} }},
		{"ip 10.0.0.1", func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.ParseIP("10.0.0.1")} }},
		{"dns a.b.example", func(c *x509.Certificate) { c.DNSNames = []string{"a.b.example"} }},
		{"email a.b.example", func(c *x509.Certificate) { c.EmailAddresses = []string{"a.b.example"} }},
		{"uri spiffe", func(c *x509.Certificate) { c.URIs = []*url.URL{mustURL("spiffe://tenant-a/w")} }},
		{"email spiffe", func(c *x509.Certificate) { c.EmailAddresses = []string{"spiffe://tenant-a/w"} }},
		{"uri one value a,b", func(c *x509.Certificate) { c.URIs = []*url.URL{mustURL("a,b")} }},
		{"uri two values a and b", func(c *x509.Certificate) { c.URIs = []*url.URL{mustURL("a"), mustURL("b")} }},
		{"dns a and b", func(c *x509.Certificate) { c.DNSNames = []string{"a", "b"} }},
		{"dns a then email b", func(c *x509.Certificate) { c.DNSNames, c.EmailAddresses = []string{"a"}, []string{"b"} }},
	}
	seen := map[string]string{}
	const u = "https://127.0.0.1:1/write"
	for _, tc := range cases {
		ca.issueWith(t, "same-cn", crt, key, tc.sans)
		id := tlsIDOf(t, crt, key, "")
		d := queueDirName(u, config.WriterOption{}, id)
		if other, dup := seen[d]; dup {
			t.Errorf("%q and %q get the same queue dir", other, tc.name)
		}
		seen[d] = tc.name
	}

	// SAN order inside one type does not matter, so a renewal that lists the
	// same names in another order keeps the queue.
	ca.issueWith(t, "same-cn", crt, key, func(c *x509.Certificate) { c.DNSNames = []string{"a", "b"} })
	ab := tlsIDOf(t, crt, key, "")
	ca.issueWith(t, "same-cn", crt, key, func(c *x509.Certificate) { c.DNSNames = []string{"b", "a"} })
	if ba := tlsIDOf(t, crt, key, ""); ab != ba {
		t.Error("SAN order changed the identity")
	}
}

// Two independent CAs with the same name sign certificates with the same
// subject and SANs. The receiver tells them apart by the verified issuer, so
// they must not share a queue; renewals from one CA still do.
func TestTLSIdentitySameNameCAs(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	for _, mode := range []struct {
		name         string
		noAKI, chain bool
		renewKeeps   bool
	}{
		{name: "authority key id", renewKeeps: true},
		{name: "chain in cert file", noAKI: true, chain: true, renewKeeps: true},
		// Nothing identifies the issuer key: every certificate gets its own
		// queue rather than risking another CA's backlog.
		{name: "no issuer key information", noAKI: true, renewKeeps: false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			a, b := newTestCA(t), newTestCA(t) // both named "test-ca"
			if !bytes.Equal(a.cert.RawSubject, b.cert.RawSubject) {
				t.Fatal("CAs should share a name")
			}
			for _, ca := range []*testCA{a, b} {
				ca.noAKI, ca.chain = mode.noAKI, mode.chain
			}
			const u = "https://127.0.0.1:1/write"
			dirOf := func(ca *testCA) string {
				ca.issue(t, "tenant", crt, key)
				return queueDirName(u, config.WriterOption{}, tlsIDOf(t, crt, key, ""))
			}
			fromA := dirOf(a)
			if fromB := dirOf(b); fromA == fromB {
				t.Fatal("certificates from two same-name CAs share a queue")
			}
			if renewed := dirOf(a); (renewed == fromA) != mode.renewKeeps {
				t.Fatalf("renewal from the same CA keeps the queue: %v, want %v", renewed == fromA, mode.renewKeeps)
			}
		})
	}
}

// A self-signed client certificate is identified by its own key.
func TestTLSIdentitySelfSigned(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	ca := newTestCA(t)
	if err := os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(ca.key)
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
	id := tlsIDOf(t, crt, key, "")
	sum := sha256.Sum256(ca.cert.RawSubjectPublicKeyInfo)
	if !strings.Contains(id, "spki:"+hex.EncodeToString(sum[:])) {
		t.Fatalf("self-signed certificate not identified by its key: %q", id)
	}
}

// Directories created by the previous release for writers with basic auth
// or headers keep their name.
func TestQueueDirNameUnchangedForExistingWriters(t *testing.T) {
	const u = "https://n9e.example.com/prometheus/v1/write"
	opt := config.WriterOption{BasicAuthUser: "u", BasicAuthPass: "p", Headers: []string{"X-Scope-OrgID", "a", "x-extra", "1"}}
	h := sha256.New()
	h.Write([]byte(u))
	fmt.Fprintf(h, "\x00basic_auth\x00%d:%s\x00%d:%s", 1, "u", 1, "p")
	fmt.Fprintf(h, "\x00header\x00%d:%s\x00%d:%s", 7, "X-Extra", 1, "1")
	fmt.Fprintf(h, "\x00header\x00%d:%s\x00%d:%s", 13, "X-Scope-Orgid", 1, "a")
	want := hex.EncodeToString(h.Sum(nil)[:8])
	if got := queueDirName(u, opt, ""); got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

// tlsReceiver records the client certificate CN of every accepted series.
type tlsReceiver struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seqs []int
	cns  []string
	down bool
}

func newTLSReceiver(t *testing.T) *tlsReceiver {
	r := &tlsReceiver{}
	r.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.down {
			w.WriteHeader(503)
			return
		}
		cn := ""
		if req.TLS != nil && len(req.TLS.PeerCertificates) > 0 {
			cn = req.TLS.PeerCertificates[0].Subject.CommonName
		}
		raw, err := snappy.Decode(nil, body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		var wr prompb.WriteRequest
		if err := wr.Unmarshal(raw); err != nil {
			w.WriteHeader(400)
			return
		}
		for _, ts := range wr.Timeseries {
			for _, l := range ts.Labels {
				if l.Name == "seq" {
					v, _ := strconv.Atoi(l.Value)
					r.seqs = append(r.seqs, v)
					r.cns = append(r.cns, cn)
				}
			}
		}
	}))
	r.srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	return r
}

func (r *tlsReceiver) setDown(d bool) { r.mu.Lock(); r.down = d; r.mu.Unlock() }
func (r *tlsReceiver) got() ([]int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.seqs...), append([]string(nil), r.cns...)
}

// The receiver picks the tenant from the client certificate. Replacing the
// certificate at the same path with one for another tenant must not send the
// old backlog with the new identity.
func TestPersistClientCertChangeIsolatesBacklog(t *testing.T) {
	logs := captureLog(t)
	dataDir, certDir := t.TempDir(), t.TempDir()
	ca := newTestCA(t)
	crt, key := filepath.Join(certDir, "client.pem"), filepath.Join(certDir, "client.key")
	r := newTLSReceiver(t)
	opt := config.WriterOption{Url: r.srv.URL}
	opt.UseTLS, opt.InsecureSkipVerify, opt.TLSCert, opt.TLSKey = true, true, crt, key

	ca.issue(t, "tenant-a", crt, key)
	r.setDown(true)
	p := newTestPersistOpts(t, dataDir, opt)
	dirA := p.senders[0].queue
	p.start()
	p.enqueue(series(0, 40))
	waitFor(t, 2*time.Second, func() bool { return p.senders[0].failures.Load() > 1 })
	p.close()

	ca.issue(t, "tenant-b", crt, key)
	r.setDown(false)
	p2 := newTestPersistOpts(t, dataDir, opt)
	if p2.senders[0].queue == dirA {
		t.Fatal("tenant b reuses the queue of tenant a")
	}
	p2.start()
	p2.enqueue(series(40, 50))
	waitFor(t, 2*time.Second, func() bool { s, _ := r.got(); return len(s) >= 10 })
	time.Sleep(100 * time.Millisecond)
	p2.close()
	seqs, cns := r.got()
	if !isSeq(seqs, 40, 50) {
		t.Fatalf("tenant b got %v, the backlog of tenant a leaked", seqs)
	}
	for _, cn := range cns {
		if cn != "tenant-b" {
			t.Fatalf("sent with certificate %q", cn)
		}
	}
	if persistqueue.ChunkBytes(filepath.Join(dataDir, dirA)) == 0 {
		t.Fatal("backlog of tenant a was removed")
	}
	if !strings.Contains(logs.String(), fmt.Sprintf(`persist_queue_id = \"%s\"`, dirA)) {
		t.Fatalf("orphan warning missing:\n%s", logs.String())
	}

	// Renewing tenant b's certificate keeps its queue.
	ca.issue(t, "tenant-b", crt, key)
	p3 := newTestPersistOpts(t, dataDir, opt)
	p3.start()
	defer p3.close()
	if p3.senders[0].queue != p2.senders[0].queue {
		t.Fatal("renewing the certificate moved the queue")
	}
}

// "Host" and "host" route to the same virtual host and share one queue.
func TestHostHeaderCaseInsensitive(t *testing.T) {
	hosts := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		hosts <- req.Host
	}))
	defer srv.Close()
	var dirs []string
	for _, name := range []string{"Host", "host", "HOST"} {
		opt := config.WriterOption{Url: srv.URL, Headers: []string{name, "tenant-a.example"}, Timeout: 2000, DialTimeout: 2000}
		w, err := newWriter(opt)
		if err != nil {
			t.Fatal(err)
		}
		isolateDial(t, &w)
		if err := w.postCtx(t.Context(), []byte("x"), false); err != nil {
			t.Fatal(err)
		}
		if got := <-hosts; got != "tenant-a.example" {
			t.Fatalf("header %q: request went to host %q", name, got)
		}
		dirs = append(dirs, queueDirName(opt.Url, opt, w.tlsIdentity))
	}
	if dirs[0] != dirs[1] || dirs[1] != dirs[2] {
		t.Fatalf("queue dirs differ: %v", dirs)
	}
}
