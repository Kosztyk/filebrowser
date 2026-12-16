package files

import (
	"encoding/json"
	"testing"
)

func TestFileVersionBrowserRoundTripAndLegacyJournal(t *testing.T) {
	before := FileVersion{Exists: true, Size: 42, Modified: 1793736185123456789, Mode: 0600, Identity: "device:inode", UID: 1, GID: 2}
	encoded, e := json.Marshal(before)
	if e != nil {
		t.Fatal(e)
	}
	// Browser JSON parse/stringify is exact because Modified is a string.
	var browser map[string]any
	if e = json.Unmarshal(encoded, &browser); e != nil {
		t.Fatal(e)
	}
	if browser["Modified"] != "1793736185123456789" {
		t.Fatal(browser)
	}
	echoed, _ := json.Marshal(browser)
	var after FileVersion
	if e = json.Unmarshal(echoed, &after); e != nil || after != before {
		t.Fatal(after, e)
	}
	legacy := `{"Exists":true,"Size":42,"Modified":1793736185123456789,"Mode":384,"Identity":"device:inode","UID":1,"GID":2}`
	if e = json.Unmarshal([]byte(legacy), &after); e != nil || after != before {
		t.Fatal("legacy journal", after, e)
	}
}
