// The Grok plan's stand-in as a program: run it, then start the server with
// SB_GROK_PLAN_API=http://127.0.0.1:4556. curl -d '{"fail":429}' …/standin changes how it answers
// (grokstandin.Options). The chats' image needs the stand-in's SDK too: ../sdk/README.md.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/Sh1d0w/switchboard-core/internal/grokstandin"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:4556", "where to listen")
	flag.Parse()
	log.Printf("the stand-in for xAI is at http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, grokstandin.New(grokstandin.Options{})))
}
