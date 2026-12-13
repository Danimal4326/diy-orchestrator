package diyinference

import "testing"

func TestMetadataAndActions(t *testing.T) {
	item := New()
	if got := item.Metadata().Kind; got != "diy-inference" {
		t.Fatalf("kind = %q", got)
	}
	actions := item.Actions()
	if len(actions) != 2 {
		t.Fatalf("actions = %d", len(actions))
	}
	if actions[0].Name != "inference.restart" || actions[1].Name != "inference.reboot" {
		t.Fatalf("actions = %+v", actions)
	}
	if !actions[1].Destructive || len(actions[1].Fields) != 1 {
		t.Fatal("reboot must be destructive and require confirmation")
	}
}
