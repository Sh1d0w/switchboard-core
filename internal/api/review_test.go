package api

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestReviewAPI(t *testing.T) {
	a, th := attachmentAPI(t)
	h := New(a.e, a.base, nil)
	other := &store.Thread{ProjectID: th.ProjectID, Kind: "chat"}
	if err := a.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	// a chat without a branch has nothing to review
	if code, out := do(t, h, "POST", "/api/v1/threads/"+th.ID+"/review/comments", "", "{}"); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "no branch") {
		t.Fatalf("no branch: %d %v", code, out)
	}
	_ = a.st.SetThreadField(th.ID, "branch", "sb/"+th.ID)
	_ = a.st.SetThreadField(other.ID, "branch", "sb/"+other.ID)
	base := "/api/v1/threads/" + th.ID + "/review"
	sha := strings.Repeat("a", 40)
	comment := func(path string, line int, body string) string {
		return fmt.Sprintf(`{"repo":"p","path":%q,"side":"new","line_start":%d,"line_end":%d,"commit":%q,"snippet":"x := 1","body":%q}`, path, line, line, sha, body)
	}

	// validation: 400 with a reason
	for name, body := range map[string]string{
		"bad repo":   strings.Replace(comment("a.go", 1, "b"), `"repo":"p"`, `"repo":"q"`, 1),
		"long path":  comment(strings.Repeat("d/", 300)+"a.go", 1, "b"),
		"bad range":  strings.Replace(comment("a.go", 5, "b"), `"line_end":5`, `"line_end":2`, 1),
		"empty body": comment("a.go", 1, ""),
		"16 KB body": comment("a.go", 1, strings.Repeat("x", 16<<10+1)),
	} {
		if code, out := do(t, h, "POST", base+"/comments", "", body); code != 400 || out["error"] == nil {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}

	code, d1 := do(t, h, "POST", base+"/comments", "", comment("a.go", 3, "first"))
	if code != 201 || d1["state"] != "draft" {
		t.Fatalf("draft: %d %v", code, d1)
	}
	_, d2 := do(t, h, "POST", base+"/comments", "", comment("b.go", 9, "second"))
	id1, id2 := d1["id"].(string), d2["id"].(string)
	if code, _ := do(t, h, "PATCH", base+"/comments/"+id1, "", `{"body":"first, edited"}`); code != 200 {
		t.Fatalf("edit: %d", code)
	}
	// another chat's id is unknown there
	if code, _ := do(t, h, "PATCH", "/api/v1/threads/"+other.ID+"/review/comments/"+id1, "", `{"body":"x"}`); code != 404 {
		t.Fatalf("edit from another chat: %d", code)
	}
	if code, _ := do(t, h, "DELETE", base+"/comments/"+id2, "", ""); code != 200 {
		t.Fatalf("delete draft: %d", code)
	}
	code, list := do(t, h, "GET", base, "", "")
	cs, _ := list["comments"].([]any)
	if code != 200 || len(cs) != 1 || cs[0].(map[string]any)["body"] != "first, edited" {
		t.Fatalf("list: %d %v", code, list)
	}

	// 51 comments in one review: refused
	var many []string
	for i := 0; i < 51; i++ {
		many = append(many, comment("c.go", i+1, "n"))
	}
	if code, _ := do(t, h, "POST", base, "", `{"comments":[`+strings.Join(many, ",")+`]}`); code != 400 {
		t.Fatalf("51 comments: %d", code)
	}

	// send the review: the draft and one comment at once
	code, sent := do(t, h, "POST", base, "", `{"body":"Overall fine.","grant":{"push":true},"drafts":true,"comments":[`+comment("c.go", 2, "now")+`]}`)
	scs, _ := sent["comments"].([]any)
	if code != 201 || len(scs) != 2 || !strings.HasPrefix(sent["review_id"].(string), "rv_") {
		t.Fatalf("send: %d %v", code, sent)
	}
	ms, _ := a.st.TakeMail(th.ID, 10, false)
	if len(ms) != 1 || ms[0].Kind != "user" || !strings.Contains(ms[0].Body, "first, edited") || !strings.Contains(ms[0].Body, "Overall fine.") {
		t.Fatalf("delivered: %+v", ms)
	}
	// a sent comment can't be deleted or edited; it can be resolved and reopened
	if code, _ := do(t, h, "DELETE", base+"/comments/"+id1, "", ""); code != 400 {
		t.Fatalf("deleted a sent comment: %d", code)
	}
	if code, _ := do(t, h, "PATCH", base+"/comments/"+id1, "", `{"body":"rewrite"}`); code == 200 {
		t.Fatal("edited a sent comment")
	}
	if code, _ := do(t, h, "PATCH", base+"/comments/"+id1, "", `{"state":"resolved"}`); code != 200 {
		t.Fatalf("resolve: %d", code)
	}
	if code, _ := do(t, h, "PATCH", base+"/comments/"+id1, "", `{"state":"open","body":"x"}`); code != 400 {
		t.Fatalf("a PATCH both editing and resolving: %d", code)
	}
	if code, out := do(t, h, "GET", base+"?limit=1&offset=1", "", ""); code != 200 || out["total"] != float64(2) || len(out["comments"].([]any)) != 1 {
		t.Fatalf("paging: %d %v", code, out)
	}
	if code, _ := do(t, h, "PATCH", base+"/comments/"+id1, "", `{"state":"open"}`); code != 200 {
		t.Fatalf("reopen: %d", code)
	}
	code, rep := do(t, h, "POST", base+"/comments/"+id1+"/replies", "", `{"body":"Any news?"}`)
	if code != 201 || rep["author"] != "user" {
		t.Fatalf("reply: %d %v", code, rep)
	}
	if code, _ := do(t, h, "POST", base+"/comments/"+id1+"/replies", "", `{"body":""}`); code != 400 {
		t.Fatalf("empty reply: %d", code)
	}

	// discard deletes drafts only
	do(t, h, "POST", base+"/comments", "", comment("d.go", 1, "draft"))
	code, out := do(t, h, "DELETE", base+"/comments", "", "")
	if code != 200 || out["deleted"] != float64(1) {
		t.Fatalf("discard: %d %v", code, out)
	}
	_, list = do(t, h, "GET", base, "", "")
	if cs, _ := list["comments"].([]any); len(cs) != 2 {
		t.Fatalf("after discard: %v", list)
	}
	if code, _ := do(t, h, "GET", "/api/v1/threads/nope/review", "", ""); code != 404 {
		t.Fatalf("unknown chat: %d", code)
	}
}
