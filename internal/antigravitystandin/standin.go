// Package antigravitystandin plays Google for the Antigravity plan's development and tests: the
// sign-in's code exchange and renewal, the account, its models and limits, and the model itself,
// scripted. The official, unmodified agy talks to it: it is an HTTP proxy that answers for
// Google's hosts under a certificate of its own (agy is told to trust it with SSL_CERT_FILE) and
// passes everything else on. It is no proof of how the real service behaves.
package antigravitystandin

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Server is the stand-in: an http.Handler that is a proxy.
type Server struct {
	Upstream *url.URL // the proxy everything else goes through (nil: straight)

	ca    *x509.Certificate
	key   *ecdsa.PrivateKey
	caPEM []byte

	certMu sync.Mutex
	certs  map[string]*tls.Certificate

	state
}

// New makes a stand-in with a certificate authority of its own.
func New() (*Server, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Switchboard Antigravity stand-in"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	s := &Server{ca: ca, key: key, certs: map[string]*tls.Certificate{},
		caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	s.reset()
	return s, nil
}

// CA is the certificate agy must trust, in PEM.
func (s *Server) CA() []byte { return s.caPEM }

// answersFor: the hosts the stand-in plays (not Google's downloads: agy itself comes from there).
func answersFor(host string) bool {
	switch host {
	case "oauth2.googleapis.com", "www.googleapis.com", "play.googleapis.com", "accounts.google.com":
		return true
	}
	return strings.HasSuffix(host, "cloudcode-pa.googleapis.com") || strings.HasSuffix(host, "antigravity-unleash.goog")
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		if r.URL.Host == "" { // (asked directly: the controls)
			s.control(w, r)
			return
		}
		http.Error(w, "the stand-in passes on HTTPS only", http.StatusBadGateway)
		return
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var up net.Conn
	if !answersFor(host) {
		if up, err = s.dial(r.Host); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer up.Close()
	}
	c, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer c.Close()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	if up != nil {
		go func() { _, _ = io.Copy(up, buf); up.Close() }()
		_, _ = io.Copy(c, up)
		return
	}
	cert, err := s.cert(host)
	if err != nil {
		log.Print(err)
		return
	}
	done := make(chan struct{})
	tc := tls.Server(&bufConn{c, buf.Reader}, &tls.Config{Certificates: []tls.Certificate{*cert}, NextProtos: []string{"http/1.1"}})
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.google(w, r, host) }), ErrorLog: log.New(io.Discard, "", 0),
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				close(done)
			}
		}}
	_ = hs.Serve(&oneConn{c: tc, done: done})
	<-done
}

// dial opens a connection to addr, through Upstream when there is one.
func (s *Server) dial(addr string) (net.Conn, error) {
	if s.Upstream == nil {
		return net.DialTimeout("tcp", addr, 20*time.Second)
	}
	c, err := net.DialTimeout("tcp", s.Upstream.Host, 20*time.Second)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(c, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n"); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, &net.OpError{Op: "proxy", Err: net.UnknownNetworkError(resp.Status)}
	}
	return &bufConn{c, br}, nil
}

func (s *Server) cert(host string) (*tls.Certificate, error) {
	s.certMu.Lock()
	defer s.certMu.Unlock()
	if c := s.certs[host]; c != nil {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, t, s.ca, &key.PublicKey, s.key)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, s.ca.Raw}, PrivateKey: key}
	s.certs[host] = c
	return c, nil
}

// bufConn is a connection some of whose bytes were read ahead.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// oneConn hands http.Server its one connection, then waits for it to end.
type oneConn struct {
	c    net.Conn
	once bool
	done chan struct{}
}

func (l *oneConn) Accept() (net.Conn, error) {
	if !l.once {
		l.once = true
		return l.c, nil
	}
	<-l.done
	return nil, io.EOF
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return l.c.LocalAddr() }
