package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var testPNG = pngOf(40, 30)

func pngOf(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

// The runner gets the files of the messages that start a turn: paths in the text, the files
// to write, and images shown to the model only when it can see.
func TestPromptCarriesAttachments(t *testing.T) {
	for _, vision := range []bool{false, true} {
		e := newTestEngine(t)
		th := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
		v := vision
		if err := e.st.SyncModels(strings.Split(th.ModelID, "/")[0], []string{"m1"}, map[string]store.Caps{"m1": {Vision: &v}}); err != nil {
			t.Fatal(err)
		}
		// OpenCode passes images on only to models configured to take them
		p, _ := e.st.Project(th.ProjectID)
		files, err := e.agentFiles(p, th)
		if err != nil || strings.Contains(files["opencode.json"], `"image"`) != vision {
			t.Errorf("vision=%v: config %v %s", vision, err, files["opencode.json"])
		}
		img, err := e.UploadAttachment(th.ID, "shot.png", testPNG)
		if err != nil {
			t.Fatal(err)
		}
		doc, _ := e.UploadAttachment(th.ID, "notes.txt", []byte("hello"))
		img.Name = "shot.png" // as the client sends it
		_ = e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "look", Attachments: []store.Attachment{*img, *doc}})
		_ = e.st.MarkSent(th.ID, []string{img.SHA, doc.SHA}) // as PostUserMessage does

		rt := &threadRT{id: th.ID, ch: make(chan struct{})}
		h := e.ctlHandler(rt)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
		var cmd Command
		if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
			t.Fatalf("vision=%v: %d %s", vision, rec.Code, rec.Body)
		}
		imgPath := "/work/.attachments/" + img.SHA[:12] + "/shot.png"
		if len(cmd.Files) != 2 || cmd.Files[0].Path != imgPath || cmd.Files[0].Image != vision || cmd.Files[1].Image {
			t.Errorf("vision=%v: files %+v", vision, cmd.Files)
		}
		if vision && cmd.Files[0].Mime != "image/png" {
			t.Errorf("image mime %q", cmd.Files[0].Mime)
		}
		_, msg, _ := strings.Cut(cmd.Text, "</switchboard-note>\n\n") // (a coordinator's turn opens with the state note: state.go)
		if !strings.HasPrefix(msg, "look\n\n[The user attached") || !strings.Contains(cmd.Text, fmt.Sprintf("%q (image/png, ", imgPath)) ||
			!strings.Contains(cmd.Text, `/notes.txt" (text/plain, 5 bytes)`) || strings.Contains(cmd.Text, "shown to you") != vision {
			t.Errorf("vision=%v: text %q", vision, cmd.Text)
		}

		// the runner fetches what the chat was sent, nothing else
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/attachments/"+img.SHA, nil))
		if rec.Code != 200 || rec.Body.String() != string(testPNG) {
			t.Errorf("fetch: %d", rec.Code)
		}
		other, _ := e.PutBlob(th.ProjectID, "other.txt", []byte("not sent"))
		for _, p := range []string{"/attachments/" + other.SHA, "/attachments/..%2F..%2Fdb"} {
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
			if rec.Code != 404 {
				t.Errorf("%s: %d, want 404", p, rec.Code)
			}
		}
	}
}

// Mid-turn messages carry their files too (as paths: a tool's result is text), and files
// survive a runner restart (requeued mail).
func TestInterjectedAttachments(t *testing.T) {
	e := newTestEngine(t)
	th := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	att, _ := e.UploadAttachment(th.ID, "a.png", testPNG)
	_ = e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "", Attachments: []store.Attachment{*att}})
	if m, _ := e.st.TakeMail(th.ID, 10, true); len(m) != 1 {
		t.Fatal("no mail")
	}
	_ = e.st.RequeueMail(th.ID)

	rt := &threadRT{id: th.ID, ch: make(chan struct{}), busy: true}
	rec := httptest.NewRecorder()
	sub := e.hub.Subscribe(th.ProjectID)
	defer e.hub.Unsubscribe(sub)
	e.ctlHandler(rt).ServeHTTP(rec, httptest.NewRequest("POST", "/interject", nil))
	for done := false; !done; { // the apps hear it was the user's message
		select {
		case ev := <-sub.C:
			if ev.Type == "interjected" {
				if !strings.Contains(string(ev.Payload), `"kinds":["user"]`) {
					t.Errorf("interjected: %s", ev.Payload)
				}
				done = true
			}
		default:
			t.Fatal("no interjected event")
		}
	}
	var out struct {
		Text  string       `json:"text"`
		Files []PromptFile `json:"files"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Files) != 1 || out.Files[0].Image || !strings.Contains(out.Text, out.Files[0].Path) {
		t.Fatalf("interjection: %s", rec.Body)
	}
}

// The apps make room for an image before it loads (the transcript doesn't jump when it
// does): its size in pixels comes with the user's attachment and with an agent's media.
func TestImageSizesForTheApps(t *testing.T) {
	e := newTestEngine(t)
	th := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	img, err := e.UploadAttachment(th.ID, "shot.png", pngOf(1280, 720))
	if err != nil || img.W != 1280 || img.H != 720 {
		t.Fatalf("upload: %+v %v", img, err)
	}
	doc, _ := e.UploadAttachment(th.ID, "notes.txt", []byte("hello"))
	atts, err := e.resolveAttachments(th.ID, []store.Attachment{{SHA: img.SHA}, {SHA: doc.SHA}})
	if err != nil || atts[0].W != 1280 || atts[0].H != 720 || atts[1].W != 0 {
		t.Fatalf("resolved: %+v %v", atts, err)
	}
	if b, _ := json.Marshal(atts[1]); strings.Contains(string(b), `"w"`) {
		t.Errorf("a file that isn't an image carries a size: %s", b)
	}
	blob, err := e.PutBlob(th.ProjectID, "chart.png", pngOf(300, 200))
	if err != nil {
		t.Fatal(err)
	}
	e.showMedia(th, blob, "", "", nil, "")
	evs, _ := e.st.RecentEvents(th.ID, []string{"media"}, 1)
	var p struct{ W, H int }
	if len(evs) != 1 || json.Unmarshal(evs[0].Payload, &p) != nil || p.W != 300 || p.H != 200 {
		t.Errorf("media: %d events, %+v", len(evs), p)
	}
}
