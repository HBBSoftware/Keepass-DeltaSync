// SPDX-License-Identifier: GPL-3.0-or-later

package kdbx

import (
	"encoding/xml"
	"fmt"
	"strings"
	"time"
)

// Tree er hele den lokale databases træ — entries og grupper, papirkurven
// medregnet — med den sti keepassxc-cli skal have for at finde hvert objekt.
// Bruges til at udføre sletninger fra serveren selv, fordi `keepassxc-cli
// merge` aldrig udfører dem (#8, docs/desktop-tombstones.md).
//
// keepassxc-cli's rm/rmdir tager kun en sti, ikke et UUID. Med skråstreg
// foran matcher den hele stien (`/Gruppe/Titel`); uden matcher den også en
// bar titel hvor som helst i træet. Ved flere ens stier tager den den første,
// den møder. Derfor er et objekt kun [Node.Addressable], når ingen andre
// objekter af samme slags har samme sti.
type Tree struct {
	Nodes map[string]*Node // efter standard-UUID
}

// Node er én entry eller gruppe i et [Tree].
type Node struct {
	UUID    string
	IsGroup bool
	// Name er gruppens navn eller entry'ens titel.
	Name string
	// ParentUUID er forældregruppens UUID ("" for Root selv).
	ParentUUID string
	// Path er argumentet til keepassxc-cli: "/A/B/Titel" for en entry,
	// "/A/B/" for en gruppe (med skråstreg til sidst, så keepassxc-cli ikke
	// selv lægger en til).
	Path string
	// Addressable er sand, når Path entydigt peger på dette objekt: navnet er
	// ikke tomt, og intet andet objekt af samme slags har samme sti.
	Addressable bool

	IsRoot       bool
	IsRecycleBin bool
	// InRecycleBin er sand for alt i papirkurvens undertræ (ikke papirkurven
	// selv).
	InRecycleBin bool

	ModifiedAt      time.Time
	LocationChanged time.Time

	// Children er de direkte børns UUID'er, entries og grupper.
	Children []string
}

// Touched er det seneste af ModifiedAt og LocationChanged: hvornår objektet
// sidst blev ændret eller flyttet lokalt.
func (n *Node) Touched() time.Time {
	if n.LocationChanged.After(n.ModifiedAt) {
		return n.LocationChanged
	}
	return n.ModifiedAt
}

// Descendants returnerer alt under gruppen uuid, i dybden først.
func (t *Tree) Descendants(uuid string) []*Node {
	var out []*Node
	var walk func(string)
	walk = func(u string) {
		n := t.Nodes[u]
		if n == nil {
			return
		}
		for _, c := range n.Children {
			if cn := t.Nodes[c]; cn != nil {
				out = append(out, cn)
				walk(c)
			}
		}
	}
	walk(uuid)
	return out
}

// IsUnder fortæller om uuid ligger et sted under gruppen ancestor.
func (t *Tree) IsUnder(uuid, ancestor string) bool {
	for n := t.Nodes[uuid]; n != nil && n.ParentUUID != ""; n = t.Nodes[n.ParentUUID] {
		if n.ParentUUID == ancestor {
			return true
		}
	}
	return false
}

// ParseTree læser en keepassxc-cli-eksport til et [Tree].
func ParseTree(xmlBytes []byte) (*Tree, error) {
	var doc treeFile
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return nil, fmt.Errorf("parse kdbx xml: %w", err)
	}
	t := &Tree{Nodes: map[string]*Node{}}
	bin := activeRecycleBinUUID(meta{RecycleBinEnabled: doc.Meta.RecycleBinEnabled, RecycleBinUUID: doc.Meta.RecycleBinUUID})
	if err := t.walk(&doc.Root.Group, "", "/", bin, true, false); err != nil {
		return nil, err
	}

	// Tvetydighed: tæl stier pr. slags. Grupper og entries kan ikke forveksles
	// (rm finder kun entries, rmdir kun grupper).
	count := map[string]int{}
	key := func(n *Node) string {
		if n.IsGroup {
			return "g" + n.Path
		}
		return "e" + n.Path
	}
	for _, n := range t.Nodes {
		count[key(n)]++
	}
	for _, n := range t.Nodes {
		n.Addressable = !n.IsRoot && n.Name != "" && count[key(n)] == 1
	}
	return t, nil
}

func (t *Tree) walk(g *treeGroup, parent, path, bin string, isRoot, parentTrashed bool) error {
	uuid, err := decodeUUID(strings.TrimSpace(g.UUID))
	if err != nil {
		return fmt.Errorf("group uuid: %w", err)
	}
	isBin := bin != "" && strings.TrimSpace(g.UUID) == bin
	gp := path
	if !isRoot {
		gp = path + g.Name + "/"
	}
	n := &Node{
		UUID:            uuid,
		IsGroup:         true,
		Name:            g.Name,
		ParentUUID:      parent,
		Path:            gp,
		IsRoot:          isRoot,
		IsRecycleBin:    isBin,
		InRecycleBin:    parentTrashed,
		ModifiedAt:      parseKdbxTimeOrZero(g.Times.LastModificationTime),
		LocationChanged: parseKdbxTimeOrZero(g.Times.LocationChanged),
	}
	t.Nodes[uuid] = n
	trashed := parentTrashed || isBin

	for _, e := range g.Entries {
		eu, err := decodeUUID(strings.TrimSpace(e.UUID))
		if err != nil {
			return fmt.Errorf("entry uuid: %w", err)
		}
		title := e.title()
		t.Nodes[eu] = &Node{
			UUID:            eu,
			Name:            title,
			ParentUUID:      uuid,
			Path:            gp + title,
			InRecycleBin:    trashed,
			ModifiedAt:      parseKdbxTimeOrZero(e.Times.LastModificationTime),
			LocationChanged: parseKdbxTimeOrZero(e.Times.LocationChanged),
		}
		n.Children = append(n.Children, eu)
	}
	for i := range g.Groups {
		child := &g.Groups[i]
		if err := t.walk(child, uuid, gp, bin, false, trashed); err != nil {
			return err
		}
		cu, _ := decodeUUID(strings.TrimSpace(child.UUID))
		n.Children = append(n.Children, cu)
	}
	return nil
}

// Egne XML-typer: træet skal kun bruge navne, titler og tider, og
// eksport-parseren i xml.go skal ikke betale for at læse titler.

type treeFile struct {
	Meta struct {
		RecycleBinEnabled string `xml:"RecycleBinEnabled"`
		RecycleBinUUID    string `xml:"RecycleBinUUID"`
	} `xml:"Meta"`
	Root struct {
		Group treeGroup `xml:"Group"`
	} `xml:"Root"`
}

type treeGroup struct {
	UUID    string      `xml:"UUID"`
	Name    string      `xml:"Name"`
	Times   groupTimes  `xml:"Times"`
	Entries []treeEntry `xml:"Entry"`
	Groups  []treeGroup `xml:"Group"`
}

type treeEntry struct {
	UUID    string     `xml:"UUID"`
	Times   entryTimes `xml:"Times"`
	Strings []struct {
		Key   string `xml:"Key"`
		Value string `xml:"Value"`
	} `xml:"String"`
}

func (e *treeEntry) title() string {
	for _, s := range e.Strings {
		if s.Key == "Title" {
			return s.Value
		}
	}
	return ""
}
