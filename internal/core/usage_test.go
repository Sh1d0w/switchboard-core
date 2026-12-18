package core

import "testing"

// What a 403 sent with a tier says: the tier when OpenRouter's error names it, else only as
// a possible cause, with OpenRouter's own message.
func TestTierRefusalNotice(t *testing.T) {
	if got := tierRefusalNotice("OR", "priority", []byte(`{"error":{"message":"Service tier 'priority' is not enabled for this workspace"}}`)); got !=
		`OR refused the "priority" service tier (HTTP 403): the account's workspace doesn't allow it. Set the service tier back to OpenRouter's default in Settings → Models (OR), or switch this chat to another model.` {
		t.Errorf("tier: %s", got)
	}
	if got := tierRefusalNotice("OR", "flex", []byte(`{"error":{"message":"This model is not available in your region"}}`)); got !=
		`OR refused a request (HTTP 403): This model is not available in your region. The provider's "flex" service tier may be the cause, if its workspace doesn't allow it (Settings → Models, OR).` {
		t.Errorf("other: %s", got)
	}
}
