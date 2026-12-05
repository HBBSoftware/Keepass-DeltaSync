// SPDX-License-Identifier: GPL-3.0-or-later

package kdbx

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// Ikonerne fra blob'erne skal ende i staging-databasens <Meta><CustomIcons>,
// én gang hver, og ParseExportFull skal kunne læse dem tilbage — det er den
// rundtur et pull + næste push går igennem (#5).
func TestCustomIconsRoundTripThroughStaging(t *testing.T) {
	icon := &CustomIcon{UUID: "11111111-2222-3333-4444-555555555555",
		Data: []byte("\x89PNG fake"), Name: "fav", Modified: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	entry := StagingEntry{UUID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", ModifiedAt: icon.Modified, Icon: icon,
		Fragment: []byte(`<UUID>qqqqqru7zMzd3e7u7u7u7g==</UUID><IconID>0</IconID><CustomIconUUID>ERERESIiMzNERFVVVVVVVQ==</CustomIconUUID><Times><LastModificationTime>2026-12-01T10:00:00Z</LastModificationTime></Times>`)}
	group := StagingGroup{UUID: "bbbbbbbb-0000-0000-0000-000000000001", Name: "G", ModifiedAt: icon.Modified,
		CustomIconUUID: icon.UUID, Icon: icon}

	xmlBytes, err := BuildStagingXMLWithGroups([]StagingEntry{entry}, []StagingGroup{group}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(xmlBytes, []byte("<Icon>")); n != 1 {
		t.Fatalf("expected the shared icon once, got %d:\n%s", n, xmlBytes)
	}
	exp, err := ParseExportFull(xmlBytes)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := exp.Icons[icon.UUID]
	if !ok || !bytes.Equal(got.Data, icon.Data) || got.Name != "fav" || !got.Modified.Equal(icon.Modified) {
		t.Fatalf("icon lost in round trip: %+v", exp.Icons)
	}
	if len(exp.Groups) != 1 || exp.Groups[0].CustomIconUUID != icon.UUID {
		t.Fatalf("group custom icon reference lost: %+v", exp.Groups)
	}

	plain, err := BuildStagingXML([]StagingEntry{entry}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plain), "<CustomIcons>") {
		t.Fatal("init-shared staging must carry icons too")
	}
}

// Uden ikoner skal <Meta> se ud som før.
func TestStagingWithoutIconsHasNoCustomIcons(t *testing.T) {
	xmlBytes, err := BuildStagingXMLWithGroups(nil, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(xmlBytes), "CustomIcons") {
		t.Fatal("empty staging must not have a CustomIcons element")
	}
}
