// SPDX-License-Identifier: GPL-3.0-or-later

package kdbx

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// nullKdbxUUID er KeePassXC's repræsentation af "ingen UUID" (16 null-bytes
// base64-encoded). Bruges som sentinel for RecycleBinUUID når recycle bin
// endnu ikke er materialiseret — den bliver først rigtig UUID efter første
// gang en entry sendes til Papirkurv.
const nullKdbxUUID = "AAAAAAAAAAAAAAAAAAAAAA=="

// kdbx4EpochToUnixOffset er antal sekunder fra 0001-01-01 UTC til Unix-
// epoken (1970-01-01). KDBX4-timestamps er int64 sekunder fra 0001-01-01,
// så for at få en time.Time bruger vi time.Unix(secs+offset, 0). offset er
// negativ pga. 0001 < 1970. Vi kan IKKE bruge time.Duration aritmetik her —
// Go's Duration overflows for spans > ~292 år (max int64 nanosekunder).
var kdbx4EpochToUnixOffset = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix()

// Entry er én entry udlæst fra en .kdbx-eksport. Fragment er det rå XML-indhold
// (uden den ydre <Entry>...</Entry>-wrapper). Det er denne fragment der krypteres
// og uploades; ved pull skal vi kunne wrappe den tilbage som <Entry>fragment</Entry>
// og fodre keepassxc-cli's import/merge.
type Entry struct {
	UUID       string    // standard UUID-format, fx "01234567-89ab-cdef-0123-456789abcdef"
	ModifiedAt time.Time
	Fragment  []byte // raw inner XML

	// ParentGroupUUID er standard-UUID på den gruppe entry'en ligger i, eller
	// "" hvis den ligger direkte i Root (sentinel — hver enhed har sin egen
	// Root-UUID). Sættes ved indsamling fra entry'ens position i gruppetræet
	// (v4 group-sync) og bæres videre til canonical.Entry.ParentGroup.
	ParentGroupUUID string

	// LocationChanged er tidspunktet entry'en sidst blev flyttet mellem
	// grupper. En flytning bumper denne, ikke nødvendigvis ModifiedAt, så
	// push-delta-tjekket skal kigge på den senere af de to (v4 group-sync).
	// Zero-time hvis ukendt.
	LocationChanged time.Time
}

// Deletion er én tombstone fra <DeletedObjects>. Pushes som DELETE-call til serveren.
type Deletion struct {
	UUID       string
	DeletedAt time.Time
}

// Group er én gruppe udlæst fra en .kdbx-eksport (v4 group-sync). Root-gruppen
// selv emittes ikke (den synkroniseres aldrig); recycle-bin-gruppen og dens
// undertræ heller ikke (lokalt/slettet). UUID er standard hex-format.
type Group struct {
	UUID            string    // standard hex-format
	ParentUUID      string    // "" = Root (sentinel)
	Name            string
	Notes           string
	IconID          int
	CustomIconUUID  string // standard hex-format, "" hvis ingen
	CreatedAt       time.Time
	ModifiedAt      time.Time
	LocationChanged time.Time

	// EnableSearching er KDBX' per-gruppe søgeflag. nil betyder "arv fra
	// forælder" (<EnableSearching>null</EnableSearching>, eller feltet
	// mangler helt); default øverst i træet er true.
	//
	// Sync bruger det IKKE — en gruppe der er skjult fra søgning
	// synkroniseres præcis som alle andre. Feltet eksponeres udelukkende
	// for browser-host's indeksering, som skal respektere at brugeren har
	// taget en gruppe ud af søgeresultater. Se docs/browser-extension.md.
	EnableSearching *bool
}

// RootGroupUUID parser XML-eksporten og returnerer Root-gruppens UUID i
// KDBX' native base64-form. Bruges af pull-flowet til at bygge en staging-
// kdbx hvis "deltasync"-gruppe har SAMME UUID som lokal Root, så
// keepassxc-cli's merge placerer nye entries direkte i Root i stedet for at
// oprette en separat undergruppe.
func RootGroupUUID(xmlBytes []byte) (string, error) {
	var doc kdbxFile
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return "", fmt.Errorf("parse kdbx xml: %w", err)
	}
	if doc.Root.Group.UUID == "" {
		return "", errors.New("root group has no UUID")
	}
	return doc.Root.Group.UUID, nil
}

// ParseExport tager en keepassxc-cli export-XML og udtrækker alle entries og
// deletions. Entries i <History>-undertræer ignoreres — det er entry'ens egen
// version-historik som serveren håndterer separat.
//
// Entries i papirkurvens undertræ (papirkurven matches via
// <Meta><RecycleBinUUID>) behandles som synthetic deletions med DeletedAt =
// entry'ens <LocationChanged>. Hele undertræet tæller med, fordi sletning af
// en GRUPPE flytter gruppen med indhold derned — entries i en slettet gruppe
// ligger altså i en undergruppe af papirkurven, ikke direkte i den. Det
// betyder at "delete i KeePassXC GUI" propagerer som faktisk sletning til
// andre enheder, selv om brugeren ikke har "Empty Recycle Bin" først.
// Trade-off: undelete (flyt entry eller gruppe tilbage ud af Papirkurv)
// virker ikke på tværs af enheder — objektet er allerede slettet på server. Hvis
// recycle-bin er deaktiveret eller endnu ikke materialiseret
// (RecycleBinUUID = null), gør synthesis intet.
func ParseExport(xmlBytes []byte) ([]Entry, []Group, []Deletion, error) {
	exp, err := ParseExportFull(xmlBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	return exp.Entries, exp.Groups, exp.Deletions, nil
}

// Export er det fulde resultat af at parse en keepassxc-cli-eksport.
// [ParseExport] er en bekvemmelighedsindpakning der kaster TrashedGroups væk.
type Export struct {
	Entries   []Entry
	Groups    []Group
	Deletions []Deletion

	// TrashedGroups er UUID'erne på de grupper der ligger i papirkurvens
	// undertræ. De emittes IKKE i Groups (de er slettet), men push-siden
	// skal kunne se forskel på "gruppen er væk fordi brugeren smed den ud"
	// og "gruppen er væk uden spor" — kun det sidste er mistænkeligt nok
	// til at udløse sikkerhedsspærren mod masse-sletning. Se
	// refuseGroupDeletion i cmd/keepass-deltasync/syncop.go.
	TrashedGroups []string

	// Icons er databasens custom ikoner fra <Meta><CustomIcons>, efter
	// standard hex-UUID. Push sender billedet med de entries og grupper der
	// peger på det; uden det nåede kun referencen frem (#5).
	Icons map[string]CustomIcon
}

// CustomIcon er ét brugerdefineret ikon. UUID er standard hex-format.
type CustomIcon struct {
	UUID     string
	Data     []byte
	Name     string
	Modified time.Time
}

// ParseExportFull er [ParseExport] med papirkurvs-konteksten bevaret.
func ParseExportFull(xmlBytes []byte) (*Export, error) {
	var doc kdbxFile
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return nil, fmt.Errorf("parse kdbx xml: %w", err)
	}

	recycleBinUUID := activeRecycleBinUUID(doc.Meta)

	exp := &Export{
		Deletions: make([]Deletion, 0, len(doc.Root.DeletedObjects.Objects)),
		Icons:     make(map[string]CustomIcon, len(doc.Meta.CustomIcons)),
	}
	// Et ikon der ikke kan læses springes over frem for at fælde hele
	// eksporten: værst tænkelige følge er at netop det ikon ikke synkes.
	for _, ic := range doc.Meta.CustomIcons {
		uuid, err := decodeUUID(strings.TrimSpace(ic.UUID))
		if err != nil {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(ic.Data))
		if err != nil || len(data) == 0 {
			continue
		}
		exp.Icons[uuid] = CustomIcon{UUID: uuid, Data: data, Name: ic.Name,
			Modified: parseKdbxTimeOrZero(ic.LastModificationTime)}
	}
	if err := collectTree(&doc.Root.Group, recycleBinUUID, true, false, time.Time{}, exp); err != nil {
		return nil, err
	}

	for _, d := range doc.Root.DeletedObjects.Objects {
		uuid, err := decodeUUID(d.UUID)
		if err != nil {
			return nil, fmt.Errorf("deleted-object uuid: %w", err)
		}
		t, err := parseKdbxTime(d.DeletionTime)
		if err != nil {
			return nil, fmt.Errorf("deletion-time for %s: %w", uuid, err)
		}
		exp.Deletions = append(exp.Deletions, Deletion{UUID: uuid, DeletedAt: t})
	}

	return exp, nil
}

// activeRecycleBinUUID returnerer recycle-bin-gruppens UUID i base64-form
// hvis recycle bin er enabled OG en gruppe faktisk er udpeget. Returnerer ""
// hvis ingen synthesis skal foretages.
func activeRecycleBinUUID(m meta) string {
	if !strings.EqualFold(strings.TrimSpace(m.RecycleBinEnabled), "True") {
		return ""
	}
	if m.RecycleBinUUID == "" || m.RecycleBinUUID == nullKdbxUUID {
		return ""
	}
	return m.RecycleBinUUID
}

// collectTree walks groups recursively og indsamler entries (med deres
// parent-gruppe), grupper og deletions. Entries i papirkurvens undertræ
// synthesizes som Deletion i stedet for at lande i entries-listen. Entries
// inde i <History>-undertræer besøges ikke — de lever som raw InnerXML på
// hver parent-entry.
//
// isRoot markerer det øverste kald: Root-gruppen emittes aldrig som en synket
// Group, og dens entries får ParentGroupUUID = "" (sentinel).
//
// parentTrashed bærer "vi er inde i papirkurven" NEDAD i rekursionen. Det er
// hele pointen: at slette en gruppe i KeePass flytter gruppen MED indhold ned
// i papirkurven, så entries i en slettet gruppe ligger i en UNDERgruppe af
// papirkurven, ikke direkte i den. Uden nedarvning blev de opsamlet som
// levende entries med en forældregruppe der samtidig blev tombstonet — og
// dukkede så op i roden på alle andre enheder. Grupper i undertræet emittes
// ikke som synkede Groups; de opsamles i Export.TrashedGroups.
//
// trashedAt er hvornår den slettede mappe blev lagt i papirkurven: det seneste
// <LocationChanged> blandt de grupper vi er gået igennem under papirkurven.
// KeePassXC flytter kun selve mappen, så entries i den beholder deres gamle
// LocationChanged. Uden trashedAt fik de et slettetidspunkt fra før deres
// sidste sync, push sendte aldrig sletningen, og serveren beholdt dem som
// levende (#8): andre enheder ventede på sletninger der aldrig kom, og en ny
// enhed fik entries'ne lagt i roden.
func collectTree(g *group, recycleBinUUID string, isRoot, parentTrashed bool, trashedAt time.Time, exp *Export) error {
	inRecycleBin := parentTrashed || (recycleBinUUID != "" && g.UUID == recycleBinUUID)
	if parentTrashed {
		if lc := parseKdbxTimeOrZero(g.Times.LocationChanged); lc.After(trashedAt) {
			trashedAt = lc
		}
	}

	// Reference som entries i denne gruppe + dens børn skal pege på: "" for
	// Root (sentinel), ellers gruppens standard-UUID.
	thisRef := ""
	if !isRoot {
		var err error
		thisRef, err = decodeUUID(g.UUID)
		if err != nil {
			return fmt.Errorf("group uuid: %w", err)
		}
	}

	for _, e := range g.Entries {
		uuid, err := decodeUUID(e.UUID)
		if err != nil {
			return fmt.Errorf("entry uuid: %w", err)
		}
		if inRecycleBin {
			// LocationChanged er tidspunktet hvor entry blev flyttet ind i
			// recycle bin — semantisk det rigtige "delete-tidspunkt". Fallback
			// til LastModificationTime hvis LocationChanged er tom (ældre
			// databaser eller corner cases).
			ts := e.Times.LocationChanged
			if ts == "" {
				ts = e.Times.LastModificationTime
			}
			t, err := parseKdbxTime(ts)
			if err != nil {
				return fmt.Errorf("recycle-bin deletion-time for entry %s: %w", uuid, err)
			}
			if trashedAt.After(t) {
				t = trashedAt
			}
			exp.Deletions = append(exp.Deletions, Deletion{UUID: uuid, DeletedAt: t})
			continue
		}
		t, err := parseKdbxTime(e.Times.LastModificationTime)
		if err != nil {
			return fmt.Errorf("modified-time for entry %s: %w", uuid, err)
		}
		exp.Entries = append(exp.Entries, Entry{
			UUID:            uuid,
			ModifiedAt:      t,
			Fragment:        []byte(e.InnerXML),
			ParentGroupUUID: thisRef,
			LocationChanged: parseKdbxTimeOrZero(e.Times.LocationChanged),
		})
	}

	for i := range g.Groups {
		child := &g.Groups[i]
		childIsRecycleBin := recycleBinUUID != "" && child.UUID == recycleBinUUID
		// Emit child som synket Group — men ikke recycle-bin'en selv, og ikke
		// noget i dens undertræ (slettet). Alt i undertræet noteres i stedet
		// som trashed, så push-siden ved hvorfor gruppen forsvandt.
		switch {
		case childIsRecycleBin:
			// Papirkurven selv synkroniseres aldrig — hverken som gruppe
			// eller som trashed. Den er lokal infrastruktur.
		case inRecycleBin:
			uuid, err := decodeUUID(child.UUID)
			if err != nil {
				return fmt.Errorf("trashed group uuid: %w", err)
			}
			exp.TrashedGroups = append(exp.TrashedGroups, uuid)
		default:
			gr, err := buildGroup(child, thisRef)
			if err != nil {
				return err
			}
			exp.Groups = append(exp.Groups, gr)
		}
		if err := collectTree(child, recycleBinUUID, false, inRecycleBin, trashedAt, exp); err != nil {
			return err
		}
	}
	return nil
}

// buildGroup konverterer en parset XML-gruppe til en eksporteret Group med
// parentRef som forælder-reference ("" = Root). Gruppe-tidsstempler parses
// lempeligt (zero-time ved tomt/ugyldigt) — de er ikke kritiske for
// indsamling, kun for merge-konfliktløsning.
func buildGroup(g *group, parentRef string) (Group, error) {
	uuid, err := decodeUUID(g.UUID)
	if err != nil {
		return Group{}, fmt.Errorf("group uuid: %w", err)
	}
	icon := 0
	if s := strings.TrimSpace(g.IconID); s != "" {
		if n, aerr := strconv.Atoi(s); aerr == nil {
			icon = n
		}
	}
	customIcon := ""
	if s := strings.TrimSpace(g.CustomIconUUID); s != "" && s != nullKdbxUUID {
		if u, cerr := decodeUUID(s); cerr == nil {
			customIcon = u
		}
	}
	return Group{
		UUID:            uuid,
		ParentUUID:      parentRef,
		Name:            g.Name,
		Notes:           g.Notes,
		IconID:          icon,
		CustomIconUUID:  customIcon,
		CreatedAt:       parseKdbxTimeOrZero(g.Times.CreationTime),
		ModifiedAt:      parseKdbxTimeOrZero(g.Times.LastModificationTime),
		LocationChanged: parseKdbxTimeOrZero(g.Times.LocationChanged),
		EnableSearching: parseTristateBool(g.EnableSearching),
	}, nil
}

// parseTristateBool læser KDBX' tri-state-booleans ("True"/"False"/"null").
// Alt andet — inklusive tom string, som betyder at elementet manglede
// helt — giver nil, dvs. "arv fra forælder".
func parseTristateBool(s string) *bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true":
		v := true
		return &v
	case "false":
		v := false
		return &v
	}
	return nil
}

// parseKdbxTimeOrZero er en lempelig variant af parseKdbxTime der returnerer
// zero-time i stedet for fejl ved tom/ugyldig input.
func parseKdbxTimeOrZero(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := parseKdbxTime(s); err == nil {
		return t
	}
	return time.Time{}
}

// decodeUUID konverterer KeePassXC's base64-encoded 16-byte UUID til standard
// hex-format med bindestreger (sådan som serveren forventer).
func decodeUUID(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", fmt.Errorf("base64 decode: %w", err)
	}
	if len(raw) != 16 {
		return "", fmt.Errorf("uuid must be 16 bytes, got %d", len(raw))
	}
	h := hex.EncodeToString(raw)
	// formatér som 8-4-4-4-12
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32]), nil
}

// parseKdbxTime accepterer både KDBX3's ISO 8601 ("2026-05-27T08:00:00Z") og
// KDBX4's base64-encoded little-endian int64 ("HtWo4Q4AAAA=") som er sekunder
// fra 0001-01-01 UTC. Hvilket format der bruges afhænger af kdbx-versionen +
// keepassxc-cli's output-konfiguration; vores parser skal kunne håndtere
// begge for at virke på tværs af databaser.
func parseKdbxTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	// ISO 8601 først (KDBX3 + nogle KDBX4-konfigurationer).
	for _, layout := range []string{
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	// Fallback: KDBX4 binary format. base64-decode → 8 bytes →
	// little-endian int64 sekunder fra 0001-01-01 UTC.
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil && len(raw) == 8 {
		secs := int64(binary.LittleEndian.Uint64(raw))
		unixSecs := secs + kdbx4EpochToUnixOffset
		return time.Unix(unixSecs, 0).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp format: %q", s)
}

// --- XML schema-typer ---
//
// Kun de felter vi rør ved er modelleret. ",innerxml" på entry fanger
// alle børn (UUID, Times, String, History, ...) som raw bytes —
// præcis det vi vil round-trippe.

type kdbxFile struct {
	XMLName xml.Name `xml:"KeePassFile"`
	Meta    meta     `xml:"Meta"`
	Root    root     `xml:"Root"`
}

type meta struct {
	RecycleBinEnabled string    `xml:"RecycleBinEnabled"` // "True"/"False"
	RecycleBinUUID    string    `xml:"RecycleBinUUID"`    // base64-encoded 16-byte UUID, nullKdbxUUID hvis ikke materialiseret
	CustomIcons       []xmlIcon `xml:"CustomIcons>Icon"`
}

type xmlIcon struct {
	UUID                 string `xml:"UUID"`
	Data                 string `xml:"Data"` // base64
	Name                 string `xml:"Name"`
	LastModificationTime string `xml:"LastModificationTime"`
}

type root struct {
	Group          group          `xml:"Group"`
	DeletedObjects deletedObjects `xml:"DeletedObjects"`
}

type group struct {
	UUID    string     `xml:"UUID"`
	Name    string     `xml:"Name"`
	Notes   string     `xml:"Notes"`
	IconID  string     `xml:"IconID"`
	// CustomIconUUID er base64 som i KDBX; tom eller null-UUID hvis ingen.
	CustomIconUUID string     `xml:"CustomIconUUID"`
	Times          groupTimes `xml:"Times"`
	// EnableSearching er "True", "False", "null" eller tom (fraværende).
	EnableSearching string  `xml:"EnableSearching"`
	Entries         []entry `xml:"Entry"`
	Groups          []group `xml:"Group"`
}

type groupTimes struct {
	CreationTime         string `xml:"CreationTime"`
	LastModificationTime string `xml:"LastModificationTime"`
	LocationChanged      string `xml:"LocationChanged"`
}

type entry struct {
	UUID     string     `xml:"UUID"`
	Times    entryTimes `xml:"Times"`
	InnerXML string     `xml:",innerxml"`
}

type entryTimes struct {
	LastModificationTime string `xml:"LastModificationTime"`
	LocationChanged      string `xml:"LocationChanged"`
}

type deletedObjects struct {
	Objects []deletedObject `xml:"DeletedObject"`
}

type deletedObject struct {
	UUID         string `xml:"UUID"`
	DeletionTime string `xml:"DeletionTime"`
}
