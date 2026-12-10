// SPDX-License-Identifier: GPL-3.0-or-later

package kdbx

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// tu er et testbart UUID: 16 bytes med værdien n, base64 som i KDBX.
func tu(n byte) string {
	b := make([]byte, 16)
	for i := range b {
		b[i] = n
	}
	return base64.StdEncoding.EncodeToString(b)
}

// th er tu(n) i standardform, som Tree bruger som nøgle.
func th(n byte) string {
	u, _ := decodeUUID(tu(n))
	return u
}

func te(n byte, title string) string {
	return fmt.Sprintf(`<Entry><UUID>%s</UUID><Times><LastModificationTime>2026-01-01T00:00:00Z</LastModificationTime>`+
		`<LocationChanged>2026-01-02T00:00:00Z</LocationChanged></Times>`+
		`<String><Key>Notes</Key><Value>x</Value></String><String><Key>Title</Key><Value>%s</Value></String>`+
		`<History><Entry><UUID>%s</UUID><String><Key>Title</Key><Value>gammel</Value></String></Entry></History></Entry>`,
		tu(n), title, tu(n))
}

func tg(n byte, name string, body ...string) string {
	return fmt.Sprintf(`<Group><UUID>%s</UUID><Name>%s</Name><Times><LastModificationTime>2026-01-01T00:00:00Z</LastModificationTime></Times>%s</Group>`,
		tu(n), name, strings.Join(body, ""))
}

func tdoc(bin byte, root string) []byte {
	binUUID := nullKdbxUUID
	if bin != 0 {
		binUUID = tu(bin)
	}
	return []byte(`<?xml version="1.0"?><KeePassFile><Meta><RecycleBinEnabled>True</RecycleBinEnabled><RecycleBinUUID>` +
		binUUID + `</RecycleBinUUID></Meta><Root>` + root + `</Root></KeePassFile>`)
}

func TestParseTreePathsAndAmbiguity(t *testing.T) {
	xml := tdoc(90, tg(1, "Root",
		te(10, "Unik"),
		te(11, "Dup"), te(12, "Dup"),
		te(13, ""),
		te(14, "a/b"), // samme fulde sti som entry 15 i gruppen "a"
		tg(2, "G", te(20, "X"), tg(3, "Under", te(30, "Y"))),
		tg(4, "G", te(40, "Z")), // to grupper med samme sti
		tg(5, "a", te(15, "b")),
		tg(90, "Papirkurv", te(91, "Unik"), tg(92, "Slettet", te(93, "W"))),
	))
	tree, err := ParseTree(xml)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		n           byte
		path        string
		addressable bool
		inBin       bool
	}{
		{1, "/", false, false},
		{10, "/Unik", true, false},
		{11, "/Dup", false, false},
		{12, "/Dup", false, false},
		{13, "/", false, false},
		{14, "/a/b", false, false},
		{15, "/a/b", false, false},
		{2, "/G/", false, false},
		{4, "/G/", false, false},
		{20, "/G/X", true, false}, // entries i to ens grupper, men forskellig titel
		{40, "/G/Z", true, false},
		{3, "/G/Under/", true, false},
		{30, "/G/Under/Y", true, false},
		{5, "/a/", true, false},
		{90, "/Papirkurv/", true, false},
		{91, "/Papirkurv/Unik", true, true}, // samme titel som 10, men anden sti
		{92, "/Papirkurv/Slettet/", true, true},
		{93, "/Papirkurv/Slettet/W", true, true},
	}
	for _, c := range cases {
		n := tree.Nodes[th(c.n)]
		if n == nil {
			t.Fatalf("node %d mangler", c.n)
		}
		if n.Path != c.path || n.Addressable != c.addressable || n.InRecycleBin != c.inBin {
			t.Errorf("node %d: path=%q addressable=%v inBin=%v, vil have %q %v %v",
				c.n, n.Path, n.Addressable, n.InRecycleBin, c.path, c.addressable, c.inBin)
		}
	}
	if !tree.Nodes[th(1)].IsRoot || !tree.Nodes[th(90)].IsRecycleBin {
		t.Error("root eller papirkurv ikke genkendt")
	}
	// History-entries må ikke blive til noder eller overskrive titlen.
	if got := tree.Nodes[th(10)].Name; got != "Unik" {
		t.Errorf("titel = %q (History lækket?)", got)
	}
	if d := tree.Descendants(th(2)); len(d) != 3 {
		t.Errorf("Descendants(G) = %d, vil have 3", len(d))
	}
	if !tree.IsUnder(th(30), th(2)) || tree.IsUnder(th(40), th(2)) {
		t.Error("IsUnder forkert")
	}
}

func TestParseTreeTouched(t *testing.T) {
	tree, err := ParseTree(tdoc(0, tg(1, "Root", te(10, "A"))))
	if err != nil {
		t.Fatal(err)
	}
	// LocationChanged (2. jan) er senere end LastModificationTime (1. jan).
	if got := tree.Nodes[th(10)].Touched().Day(); got != 2 {
		t.Errorf("Touched dag = %d, vil have 2", got)
	}
}
