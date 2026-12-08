package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func docxBytes(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create("[Content_Types].xml")
	_, _ = w.Write([]byte(`<?xml version="1.0"?><Types/>`))
	w, _ = z.Create("word/document.xml")
	_, _ = w.Write([]byte(`<w:document><w:body><w:p><w:r><w:t>Quick scan</w:t></w:r></w:p></w:body></w:document>`))
	_ = z.Close()
	return b.Bytes()
}

// Files the user sent a chat go on with an agent's task or message when it names them (any
// kind of file), or, for a task naming none, those of the user's latest message. On
// 2026-12-07 a coordinator gave a planner the path of a .docx the user sent it, which the
// planner's workspace never had.
func TestFilesTravelWithTasks(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	ctx := context.Background()

	userSends := func(text string, files ...*store.Attachment) {
		t.Helper()
		var atts []store.Attachment
		var shas []string
		for _, f := range files {
			atts, shas = append(atts, *f), append(shas, f.SHA)
		}
		if err := e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: "user", Body: text, Attachments: atts}); err != nil {
			t.Fatal(err)
		}
		_ = e.st.MarkSent(lead.ID, shas)
	}
	next := func(th *store.Thread) Command {
		t.Helper()
		rec := httptest.NewRecorder()
		e.ctlHandler(&threadRT{id: th.ID, ch: make(chan struct{})}).ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
		var cmd Command
		if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
			t.Fatalf("%s: /next %d %s", th.ID, rec.Code, rec.Body)
		}
		_, _ = e.st.ConfirmMail(th.ID, cmd.MailIDs) // (its turn started: run_started)
		return cmd
	}
	fetch := func(th *store.Thread, sha string) int {
		rec := httptest.NewRecorder()
		e.ctlHandler(&threadRT{id: th.ID, ch: make(chan struct{})}).ServeHTTP(rec, httptest.NewRequest("GET", "/attachments/"+sha, nil))
		return rec.Code
	}
	spawn := func(parent *store.Thread, task string) (*store.Thread, string) {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"role": "planner", "task": task})
		out, err := e.callTool(ctx, nil, parent, "spawn_agent", args)
		if err != nil {
			t.Fatal(err)
		}
		kids, _ := e.st.Children(parent.ID)
		for i := range kids {
			if strings.Contains(out, kids[i].ID) {
				return &kids[i], out
			}
		}
		t.Fatalf("no child in %q", out)
		return nil, ""
	}
	paths := func(cmd Command) []string {
		var out []string
		for _, f := range cmd.Files {
			out = append(out, f.Path)
		}
		return out
	}

	doc, err := e.UploadAttachment(lead.ID, "Quick Scan User Story.docx", docxBytes(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Mime, "wordprocessingml") {
		t.Errorf("a .docx is a Word document, not %q", doc.Mime)
	}
	shot, _ := e.UploadAttachment(lead.ID, "flow.png", testPNG)
	userSends("plan this flow", doc, shot)
	docPath, shotPath := AttachmentPath(*doc), AttachmentPath(*shot)

	// the main chat is told it can't open the .docx, and that an agent gets it
	if cmd := next(lead); !strings.Contains(cmd.Text, leanFilesNote) {
		t.Errorf("lead's turn: %q", cmd.Text)
	}

	// a task naming the file's path: the planner has it, and only it
	planner, out := spawn(lead, "Extract the user story from "+docPath+" and map the portal's flow.")
	if !strings.Contains(out, "These files went with it, at the same paths in the recipient's workspace: \""+docPath+"\".") {
		t.Errorf("spawn result: %q", out)
	}
	cmd := next(planner)
	if !slices.Equal(paths(cmd), []string{docPath}) || !strings.Contains(cmd.Text, "[Files the user sent, passed on to you with this message.") ||
		!strings.Contains(cmd.Text, docPath) {
		t.Errorf("planner's turn: files %v, text %q", paths(cmd), cmd.Text)
	}
	if fetch(planner, doc.SHA) != 200 || fetch(planner, shot.SHA) != 404 {
		t.Errorf("planner fetches: doc %d, screenshot %d (want 200, 404)", fetch(planner, doc.SHA), fetch(planner, shot.SHA))
	}

	// a task naming none: the files of the user's latest message
	other, out := spawn(lead, "Read the attached user story and list its requirements.")
	if got := paths(next(other)); !slices.Equal(got, []string{docPath, shotPath}) || !strings.Contains(out, "These files went with it") {
		t.Errorf("a task naming none: %v, %q", got, out)
	}
	// a task by name alone
	byName, _ := spawn(lead, "Turn flow.png into a diagram.")
	if got := paths(next(byName)); !slices.Equal(got, []string{shotPath}) {
		t.Errorf("by name: %v", got)
	}

	// a file sent later reaches the planner with a message naming it
	spec, _ := e.UploadAttachment(lead.ID, "spec.pdf", []byte("%PDF-1.4\n%fake\n"))
	userSends("and this spec", spec)
	args, _ := json.Marshal(map[string]string{"to": planner.ID, "text": "The user sent spec.pdf too: fold it in."})
	out, err = e.callTool(ctx, nil, lead, "send_message", args)
	if err != nil || !strings.Contains(out, AttachmentPath(*spec)) {
		t.Fatalf("send_message: %q %v", out, err)
	}
	if cmd := next(planner); !slices.Equal(paths(cmd), []string{AttachmentPath(*spec)}) || fetch(planner, spec.SHA) != 200 {
		t.Errorf("the message's files: %v", paths(cmd))
	}
	// the apps see what went with it: the agent_message event names the files
	evs, _ := e.st.Events(planner.ProjectID, planner.ID, 0, 0)
	named := false
	for _, ev := range evs {
		if ev.Type == "agent_message" && strings.Contains(string(ev.Payload), `"files":["spec.pdf"]`) {
			named = true
		}
	}
	if !named {
		t.Error("the agent_message event doesn't name the file that went with it")
	}
	// a message naming nothing carries nothing
	args, _ = json.Marshal(map[string]string{"to": byName.ID, "text": "Keep it short."})
	if out, _ := e.callTool(ctx, nil, lead, "send_message", args); out != "Sent." {
		t.Errorf("a message naming no file: %q", out)
	}

	// a fresh workspace gets them again (the runner's hello)
	if got, _ := e.st.SentFiles(planner.ID); len(got) != 2 {
		t.Errorf("planner's files for a fresh workspace: %+v", got)
	}

	// and the planner can hand one on, to a sibling
	args, _ = json.Marshal(map[string]string{"to": byName.ID, "text": "Check spec.pdf against your diagram."})
	if out, err := e.callTool(ctx, nil, planner, "send_message", args); err != nil || !strings.Contains(out, "spec.pdf") {
		t.Errorf("planner's message: %q %v", out, err)
	}
	if fetch(byName, spec.SHA) != 200 || fetch(byName, doc.SHA) != 404 {
		t.Errorf("sibling fetches: spec %d, doc %d", fetch(byName, spec.SHA), fetch(byName, doc.SHA))
	}
	// an agent's mail can't carry a file its recipient wasn't granted
	_ = e.st.PutMail(&store.Mail{ThreadID: other.ID, FromThread: planner.ID, Kind: "agent", Body: "x", Attachments: []store.Attachment{*spec}})
	if got, _ := e.st.SentFiles(other.ID); len(got) != 2 {
		t.Errorf("an ungranted file rode on an agent's mail: %+v", got)
	}

	// a chat nobody handed it to can't fetch it
	stranger := &store.Thread{ProjectID: lead.ProjectID, Kind: "orchestrator", ModelID: lead.ModelID}
	_ = e.st.CreateThread(stranger)
	if fetch(stranger, doc.SHA) != 404 {
		t.Error("a chat that wasn't handed the file fetched it")
	}

	// a report naming a file its coordinator already has hands nothing again
	next(lead) // (the user's own "and this spec", still waiting for the lead)
	if err := e.deliverMail(planner, lead, "report", "Done: read "+docPath, runNote{}); err != nil {
		t.Fatal(err)
	}
	if cmd := next(lead); len(cmd.Files) != 0 || strings.Contains(cmd.Text, "passed on to you") {
		t.Errorf("the lead was handed its own file again: %v", paths(cmd))
	}
	// a spawn Switchboard starts (an automation, the memory tidy) gets no user files
	if sys, err := e.spawn(lead, "scheduled", "Nightly check of the portal.", "", store.Grant{}); err != nil {
		t.Fatal(err)
	} else if got, _ := e.st.SentFiles(sys.ID); len(got) != 0 {
		t.Errorf("a system spawn got the user's files: %+v", got)
	}

	// deleting the agents keeps the files the main chat still has
	orphans, err := e.st.DeleteThreads([]string{planner.ID, other.ID, byName.ID})
	if err != nil || slices.Contains(orphans, doc.SHA) || slices.Contains(orphans, spec.SHA) {
		t.Errorf("deleting the agents: orphans %v, %v", orphans, err)
	}
}

// A file named by its path goes, not the others of the same name; a name counts only as a
// word of its own.
func TestHandFilesMatching(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	var shots []*store.Attachment
	for i := 0; i < 11; i++ { // eleven pasted screenshots, all "image.png"
		a, err := e.UploadAttachment(lead.ID, "image.png", pngOf(10+i, 10))
		if err != nil {
			t.Fatal(err)
		}
		shots = append(shots, a)
		_ = e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: "user", Body: "shot", Attachments: []store.Attachment{*a}})
		_ = e.st.MarkSent(lead.ID, []string{a.SHA})
	}
	notes, _ := e.UploadAttachment(lead.ID, "notes.txt", []byte("n"))
	_ = e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: "user", Body: "n", Attachments: []store.Attachment{*notes}})
	_ = e.st.MarkSent(lead.ID, []string{notes.SHA})
	kid := &store.Thread{ProjectID: lead.ProjectID, ParentID: lead.ID, Kind: "sub", ModelID: lead.ModelID}
	_ = e.st.CreateThread(kid)

	last := shots[10]
	if got := e.handFiles(lead, kid, "Fix what "+AttachmentPath(*last)+" shows.", false); len(got) != 1 || got[0].SHA != last.SHA {
		t.Errorf("by path: %d files, want the one named", len(got))
	}
	for _, text := range []string{"See release-notes.txt", "Edit src/notes.txt", "the notes.txt.bak file", "no file"} {
		if got := e.handFiles(lead, kid, text, false); len(got) != 0 {
			t.Errorf("%q handed %d files", text, len(got))
		}
	}
	if got := e.handFiles(lead, kid, "Use NOTES.TXT, please.", false); len(got) != 1 || got[0].SHA != notes.SHA {
		t.Errorf("by name, any case: %+v", got)
	}
	if got := e.handFiles(lead, kid, "Use notes.txt again.", false); len(got) != 0 {
		t.Errorf("a file the recipient holds was handed again: %+v", got)
	}
}
