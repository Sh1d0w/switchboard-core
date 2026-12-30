// The Antigravity plan's stand-in as a program: a proxy for a server's HTTPS_PROXY. It writes
// the certificate agy must trust (SSL_CERT_FILE) to -ca.
package main

import (
	"flag"
	"log"
	"net/http"
	"net/url"
	"os"

	"github.com/Sh1d0w/switchboard-core/internal/antigravitystandin"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8791", "listen address")
	ca := flag.String("ca", "standin-ca.pem", "where to write its certificate")
	upstream := flag.String("upstream", os.Getenv("HTTPS_PROXY"), "the proxy for everything that isn't Google's")
	flag.Parse()
	s, err := antigravitystandin.New()
	if err != nil {
		log.Fatal(err)
	}
	if *upstream != "" {
		if s.Upstream, err = url.Parse(*upstream); err != nil {
			log.Fatal(err)
		}
	}
	if err := os.WriteFile(*ca, s.CA(), 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("Antigravity stand-in on %s, certificate in %s", *addr, *ca)
	log.Fatal(http.ListenAndServe(*addr, s))
}
