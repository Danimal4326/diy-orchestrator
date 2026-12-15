package diyinference

import "testing"

func TestMetadataAndActions(t *testing.T) {
	item := New()
	if got := item.Metadata().Kind; got != "diy-inference" {
		t.Fatalf("kind = %q", got)
	}
	actions := item.Actions()
	if len(actions) != 5 {
		t.Fatalf("actions = %d", len(actions))
	}
	if actions[0].Name != "inference.restart" || actions[1].Name != "inference.reboot" ||
		actions[2].Name != "settings.get" || actions[3].Name != "settings.set" ||
		actions[4].Name != "settings.restart" {
		t.Fatalf("actions = %+v", actions)
	}
	if !actions[1].Destructive || len(actions[1].Fields) != 1 {
		t.Fatal("reboot must be destructive and require confirmation")
	}
	if len(actions[3].Fields) != 2 {
		t.Fatal("settings.set must take values and restart")
	}
}
