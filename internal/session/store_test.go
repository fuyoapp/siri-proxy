package session

import (
	"testing"
	"time"

	"siri-proxy/internal/protocol"
)

func TestStoreSaveGetExpireAndDelete(t *testing.T) {
	now := time.Unix(1700000000, 0)
	st := NewStore(10 * time.Minute)
	st.now = func() time.Time { return now }

	msgs := []protocol.Message{{Role: "user", Parts: []protocol.Part{{Type: "text", Text: "你好"}}}}
	st.Save("sess_1", "chat", protocol.RequestMode{Mode: "chat", ContentKey: "content"}, msgs)

	// Mutating caller slice must not affect stored record.
	msgs[0].Parts[0].Text = "mutated"

	got, ok := st.Get("sess_1")
	if !ok || got.Messages[0].Parts[0].Text != "你好" {
		t.Fatalf("unexpected stored record: ok=%v rec=%+v", ok, got)
	}

	// Expire after TTL.
	now = now.Add(11 * time.Minute)
	if _, ok := st.Get("sess_1"); ok {
		t.Fatalf("expected session to expire after TTL")
	}

	// Re-save and delete.
	st.Save("sess_2", "compose", protocol.RequestMode{Mode: "compose", ContentKey: "body"}, msgs)
	if !st.Delete("sess_2") {
		t.Fatalf("expected Delete to return true for existing session")
	}
	if _, ok := st.Get("sess_2"); ok {
		t.Fatalf("expected session to be gone after Delete")
	}
}
