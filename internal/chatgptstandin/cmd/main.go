// The ChatGPT plan's stand-in as a program: run it, then start the server with
// SB_CHATGPT_PLAN_API=http://127.0.0.1:4555. curl -d '{"fail":"…","status":429}' …/standin
// changes how it answers (chatgptstandin.Options).
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/Sh1d0w/switchboard-core/internal/chatgptstandin"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:4555", "where to listen")
	account := flag.String("account", "", "the email address that signs in")
	flag.Parse()
	s, err := chatgptstandin.New(chatgptstandin.Options{Account: *account})
	if err != nil {
		log.Fatal(err)
	}
	s.URL = "http://" + *addr
	log.Printf("the stand-in for OpenAI is at %s", s.URL)
	log.Fatal(http.ListenAndServe(*addr, s))
}
