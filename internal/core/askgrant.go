package core

// A question an agent asks with ask_user can carry its subject: one pull request, and the
// one action the agent needs the user's say-so for (take it out of draft, or merge it).
// The user's plain Yes to such a question is their own word, so it permits that action —
// exactly that one, on that one request, in that one chat, for the turn their answer
// starts, and spent the first time it is used (store.Grant.Ask / store.UseAskGrant).
//
// Everything else stays as it was: it never permits a push, never another request, never
// another repository, and a "No", a free answer or a question without this subject permits
// nothing at all. What the permission covers is written into the question the user reads
// (askPRLine), so what they say Yes to is what they saw.

import (
	"fmt"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// askYes is the answer that permits: exactly what the apps' Yes button sends for a confirm
// question (anything the user types instead is just an answer, and permits nothing).
const askYes = "Yes"

// askPRLine is the sentence appended to such a question: what Yes lets the agent do, in
// the words of the action itself. It is the permission the user is being asked for.
func askPRLine(pr *store.AskedPR, kind string) string {
	word := "pull request"
	if kind == "gitlab" {
		word = "merge request"
	}
	switch pr.Action {
	case "merge":
		return fmt.Sprintf("Answering Yes lets this agent take %s #%d in %s out of draft and merge it. Nothing else: no other request, no push.",
			word, pr.Number, pr.Repo)
	default:
		return fmt.Sprintf("Answering Yes lets this agent mark %s #%d in %s ready for review (out of draft). Nothing else: it does not merge it, and no other request, no push.",
			word, pr.Number, pr.Repo)
	}
}

// askedPRGrant is the permission an answer carries: the question's subject when the user
// said Yes to it, and nothing otherwise.
func askedPRGrant(it *store.InboxItem, ask Ask, answer string) *store.AskedPR {
	if it == nil || it.Kind != "question" || ask.PR == nil || ask.Kind != "confirm" {
		return nil
	}
	if answer != askYes {
		return nil
	}
	pr := *ask.PR
	if pr.Repo == "" || pr.Number <= 0 || (pr.Action != "ready" && pr.Action != "merge") {
		return nil
	}
	return &pr
}

// askPRHint tells an agent how to ask for the permission it is missing.
func askPRHint(repo string, num int, action string) string {
	return fmt.Sprintf(" To ask the user for it: ask_user with pull_request {repo: %q, number: %d, action: %q} and kind confirm; their Yes permits that one action on that one request.",
		repo, num, action)
}
