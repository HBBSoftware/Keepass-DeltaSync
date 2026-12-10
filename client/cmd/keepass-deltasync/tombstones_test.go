// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gitlab.com/Star95/keepass-deltasync/client/internal/config"
	"gitlab.com/Star95/keepass-deltasync/client/internal/kdbx"
)

// --- små XML-byggere til testdatabaser ---

func xu(n byte) string { // KDBX-base64
	b := make([]byte, 16)
	for i := range b {
		b[i] = n
	}
	return base64.StdEncoding.EncodeToString(b)
}

func hu(n byte) string { // standardform
	b := make([]byte, 16)
	for i := range b {
		b[i] = n
	}
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// tidspunkter: alle objekter er ændret jan 2026; sletninger sker feb 2026.
var (
	tOld   = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tDel   = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	tFresh = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
)

func xe(n byte, title string, mod time.Time) string {
	ts := mod.Format(time.RFC3339)
	return fmt.Sprintf(`<Entry><UUID>%s</UUID><Times><LastModificationTime>%s</LastModificationTime><LocationChanged>%s</LocationChanged></Times>`+
		`<String><Key>Title</Key><Value>%s</Value></String></Entry>`, xu(n), ts, ts, title)
}

func xg(n byte, name string, body ...string) string {
	ts := tOld.Format(time.RFC3339)
	return fmt.Sprintf(`<Group><UUID>%s</UUID><Name>%s</Name><Times><LastModificationTime>%s</LastModificationTime><LocationChanged>%s</LocationChanged></Times>%s</Group>`,
		xu(n), name, ts, ts, strings.Join(body, ""))
}

func xdoc(bin byte, body ...string) []byte {
	binUUID := "AAAAAAAAAAAAAAAAAAAAAA=="
	if bin != 0 {
		binUUID = xu(bin)
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><KeePassFile><Meta><RecycleBinEnabled>True</RecycleBinEnabled><RecycleBinUUID>` +
		binUUID + `</RecycleBinUUID></Meta><Root>` + xg(1, "Root", body...) + `</Root></KeePassFile>`)
}

func pendingAt(t time.Time, ns ...byte) map[string]config.Tombstone {
	m := map[string]config.Tombstone{}
	for _, n := range ns {
		m[hu(n)] = config.Tombstone{DeletedAt: t.Format(time.RFC3339), Pending: true}
	}
	return m
}

// knownAll lader som om serveren har set alle objekterne 1-255.
func knownAll() map[string]string {
	m := map[string]string{}
	for n := 1; n < 256; n++ {
		m[hu(byte(n))] = tOld.Format(time.RFC3339)
	}
	return m
}

func uuidsOf(nodes []*kdbx.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.UUID)
	}
	sort.Strings(out)
	return out
}

func want(ns ...byte) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, hu(n))
	}
	sort.Strings(out)
	return out
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mustTree(t *testing.T, xml []byte) *kdbx.Tree {
	t.Helper()
	tree, err := kdbx.ParseTree(xml)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// --- planlægning ---

func TestPlanTombstonesEntries(t *testing.T) {
	tree := mustTree(t, xdoc(90,
		xe(10, "Slet mig", tOld),
		xe(11, "Ændret bagefter", tFresh),
		xe(12, "Dup", tOld), xe(13, "Dup", tOld),
		xe(14, "", tOld),
		xg(90, "Papirkurv", xe(91, "Allerede smidt ud", tOld)),
	))
	tombs := pendingAt(tDel, 10, 11, 12, 14, 91, 99, 1, 90) // 99 findes ikke; 1 er roden; 90 papirkurven
	p := planTombstones(tree, tombs, knownAll())

	if got := uuidsOf(p.remove); !eq(got, want(10)) {
		t.Errorf("remove = %v", got)
	}
	if got := sorted(p.keep); !eq(got, want(11)) {
		t.Errorf("keep = %v", got)
	}
	if got := uuidsOf(p.ambiguous); !eq(got, want(12, 14)) {
		t.Errorf("ambiguous = %v", got)
	}
	if got := sorted(p.done); !eq(got, want(91, 99, 1, 90)) {
		t.Errorf("done = %v", got)
	}
}

func TestPlanTombstonesWholeGroup(t *testing.T) {
	// Gruppen 2 og alt i den er slettet: kun gruppen køres med rmdir.
	tree := mustTree(t, xdoc(0, xg(2, "Mappe", xe(20, "A", tOld), xg(3, "Under", xe(30, "B", tOld)))))
	p := planTombstones(tree, pendingAt(tDel, 2, 3, 20, 30), knownAll())
	if got := uuidsOf(p.remove); !eq(got, want(2)) {
		t.Errorf("remove = %v, vil kun have gruppen", got)
	}
	if got := sorted(p.covered); !eq(got, want(3, 20, 30)) {
		t.Errorf("covered = %v", got)
	}
	if len(p.done) != 0 {
		t.Errorf("done = %v; det dækkede må først markeres efter kontrollen", p.done)
	}
}

func TestPlanTombstonesGroupWithNewContentIsKept(t *testing.T) {
	// Pc A slettede "Mappe", mens pc B lagde en ny entry i den.
	tree := mustTree(t, xdoc(0, xg(2, "Mappe", xe(20, "Gammel", tOld), xe(21, "Ny", tFresh))))
	p := planTombstones(tree, pendingAt(tDel, 2, 20), knownAll())
	if got := sorted(p.keep); !eq(got, want(2)) {
		t.Errorf("keep = %v, gruppen skal blive stående", got)
	}
	if got := uuidsOf(p.remove); !eq(got, want(20)) {
		t.Errorf("remove = %v, den gamle entry skal stadig slettes", got)
	}
}

func TestPlanTombstonesGroupTakesKnownContentAlong(t *testing.T) {
	// Kun gruppens sletning er kommet (ældre klient, Android, eller resten er
	// på vej). Indholdet er kendt af serveren og ikke ændret: det følger med.
	tree := mustTree(t, xdoc(0, xg(2, "Mappe", xe(20, "A", tOld), xg(3, "Under", xe(30, "B", tOld)))))
	p := planTombstones(tree, pendingAt(tDel, 2), knownAll())
	if got := uuidsOf(p.remove); !eq(got, want(2)) {
		t.Errorf("remove = %v", got)
	}
	if len(p.keep) != 0 {
		t.Errorf("keep = %v", p.keep)
	}
}

func TestPlanTombstonesUnsyncedContentKeepsGroup(t *testing.T) {
	// Entry 21 er oprettet her og aldrig sendt; serveren kender den ikke.
	tree := mustTree(t, xdoc(0, xg(2, "Mappe", xe(20, "A", tOld), xe(21, "Ikke sendt", tOld))))
	known := knownAll()
	delete(known, hu(21))
	p := planTombstones(tree, pendingAt(tDel, 2), known)
	if got := sorted(p.keep); !eq(got, want(2)) {
		t.Errorf("keep = %v, gruppen skal blive stående", got)
	}
	if len(p.remove) != 0 {
		t.Errorf("remove = %v", uuidsOf(p.remove))
	}
}

func TestPlanTombstonesFreshContentDeepDownKeepsAllAncestors(t *testing.T) {
	// 2 > 3 > 31 (ny). Både 2 og 3 er slettet, men 31 er ændret bagefter.
	tree := mustTree(t, xdoc(0, xg(2, "Ydre", xg(3, "Indre", xe(30, "A", tOld), xe(31, "Ny", tFresh)))))
	p := planTombstones(tree, pendingAt(tDel, 2, 3, 30), knownAll())
	if got := sorted(p.keep); !eq(got, want(2, 3)) {
		t.Errorf("keep = %v", got)
	}
	if got := uuidsOf(p.remove); !eq(got, want(30)) {
		t.Errorf("remove = %v", got)
	}
}

func TestPlanTombstonesAmbiguousGroupDoesNotCoverChildren(t *testing.T) {
	// To grupper "G"; den slettede kan ikke findes entydigt, men dens entry kan.
	tree := mustTree(t, xdoc(0, xg(2, "G", xe(20, "Kun her", tOld)), xg(3, "G", xe(30, "Anden", tOld))))
	p := planTombstones(tree, pendingAt(tDel, 2, 20), knownAll())
	if got := uuidsOf(p.ambiguous); !eq(got, want(2)) {
		t.Errorf("ambiguous = %v", got)
	}
	if got := uuidsOf(p.remove); !eq(got, want(20)) {
		t.Errorf("remove = %v", got)
	}
}

func TestPlanTombstonesIgnoresDone(t *testing.T) {
	tree := mustTree(t, xdoc(0, xe(10, "A", tOld)))
	tombs := map[string]config.Tombstone{hu(10): {DeletedAt: tDel.Format(time.RFC3339)}} // ikke Pending
	p := planTombstones(tree, tombs, knownAll())
	if len(p.remove)+len(p.done)+len(p.keep)+len(p.ambiguous)+len(p.covered) != 0 {
		t.Errorf("udførte sletninger skal ikke planlægges igen: %+v", p)
	}
}

// --- tilstand og push ---

func TestAddTombstoneDoesNotRequeueDone(t *testing.T) {
	db := &config.Database{}
	db.AddTombstone(hu(10), tDel)
	if db.PendingTombstones() != 1 {
		t.Fatal("ny sletning skal vente")
	}
	tb := db.Tombstones[hu(10)]
	tb.Pending = false
	db.Tombstones[hu(10)] = tb

	db.AddTombstone(hu(10), tDel) // fuldt pull sender den samme igen
	if db.PendingTombstones() != 0 {
		t.Error("samme sletning igen må ikke sættes i kø")
	}
	db.AddTombstone(hu(10), tFresh) // nyere sletning
	if db.PendingTombstones() != 1 {
		t.Error("nyere sletning skal sættes i kø")
	}
}

func TestTombstoneHoldsAndRequeue(t *testing.T) {
	db := &config.Database{Tombstones: map[string]config.Tombstone{
		hu(10): {DeletedAt: tDel.Format(time.RFC3339)},
	}}
	if !tombstoneHolds(db, hu(10), tOld) {
		t.Error("uændret objekt efter sletning: må ikke pushes")
	}
	if tombstoneHolds(db, hu(10), tFresh) {
		t.Error("objekt ændret efter sletningen: skal pushes")
	}
	if !knownDeleted(db, hu(10)) || knownDeleted(db, hu(11)) {
		t.Error("knownDeleted forkert")
	}
	// Dukket op igen uden ændring (KeePassXC gemte en gammel udgave): i kø igen.
	requeueResurrected(db, hu(10), tOld)
	if db.PendingTombstones() != 1 {
		t.Error("genopstået objekt skal sættes i kø igen")
	}
	if got := withoutKnownDeleted(db, []string{hu(10), hu(11)}); !eq(got, []string{hu(11)}) {
		t.Errorf("withoutKnownDeleted = %v", got)
	}
}

// --- mod den rigtige keepassxc-cli ---

const testPassword = "test123"

// realCLI bygger en testdatabase med keepassxc-cli og en runEnv til den.
func realCLI(t *testing.T, xml []byte) *runEnv {
	t.Helper()
	bin, err := exec.LookPath("keepassxc-cli")
	if err != nil {
		t.Skipf("keepassxc-cli not available: %v", err)
	}
	cli, err := kdbx.NewCLI(bin)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	xmlPath := filepath.Join(dir, "in.xml")
	if err := os.WriteFile(xmlPath, xml, 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "local.kdbx")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	if err := cli.Import(ctx, xmlPath, dbPath, []byte(testPassword)); err != nil {
		t.Fatal(err)
	}
	return &runEnv{ctx: ctx, cli: cli, quiet: true, password: []byte(testPassword),
		db: &config.Database{Name: "test", LocalPath: dbPath}}
}

func exportTree(t *testing.T, e *runEnv) *kdbx.Tree {
	t.Helper()
	x, err := e.cli.Export(e.ctx, e.db.LocalPath, e.password)
	if err != nil {
		t.Fatal(err)
	}
	return mustTree(t, x)
}

// Issue #8's eksempel: en sletning fra en anden enhed skal faktisk udføres,
// og den efterfølgende push må ikke sende den tilbage.
func TestApplyTombstonesWithKeepassxcCLI(t *testing.T) {
	e := realCLI(t, xdoc(0,
		xe(10, "Slet mig", tOld),
		xe(11, "Bliver", tOld),
		xe(12, "Dup", tOld), xe(13, "Dup", tOld),
		xg(2, "Mappe", xe(20, "I mappen", tOld), xg(3, "Under", xe(30, "Dybt", tOld))),
		xg(4, "Halv", xe(40, "Med sletning", tOld), xe(41, "Uden egen sletning", tOld)),
		xg(5, "Ny her", xe(50, "Gammel", tOld), xe(51, "Ikke sendt", tOld)),
	))
	e.db.Tombstones = pendingAt(tDel, 10, 13, 2, 3, 20, 30, 4, 40, 5, 50)
	e.db.EntryStates = knownAll()
	delete(e.db.EntryStates, hu(51)) // 51 er oprettet her og aldrig sendt

	applied, changed, err := e.applyTombstones()
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("filen skulle være ændret")
	}
	tree := exportTree(t, e)

	// I papirkurven: 10, gruppen 2 og gruppen 4 med alt indhold.
	for _, n := range []byte{10, 2, 3, 20, 30, 4, 40, 41} {
		if node := tree.Nodes[hu(n)]; node == nil || !node.InRecycleBin {
			t.Errorf("%d skulle ligge i papirkurven", n)
		}
	}
	// Urørt: 11 (ingen sletning), 12 og 13 (tvetydige), gruppen 5 (rummer
	// noget serveren ikke har set), men 50 med egen sletning er væk.
	for _, n := range []byte{11, 12, 13, 5, 51} {
		if node := tree.Nodes[hu(n)]; node == nil || node.InRecycleBin {
			t.Errorf("%d skulle være urørt", n)
		}
	}
	if node := tree.Nodes[hu(50)]; node == nil || !node.InRecycleBin {
		t.Error("50 skulle ligge i papirkurven")
	}
	if applied != 8 {
		t.Errorf("applied = %d, vil have 8", applied)
	}
	if tb := e.db.Tombstones[hu(5)]; !tb.Keep || tb.Pending {
		t.Errorf("gruppen 5 bliver stående og skal sendes igen: %+v", tb)
	}
	if knownDeleted(e.db, hu(5)) || tombstoneHolds(e.db, hu(5), tOld) || keptAt(e.db, hu(5)).IsZero() {
		t.Error("en beholdt gruppe skal pushes med nyt LocationChanged")
	}
	for _, n := range []byte{10, 2, 3, 20, 30, 4, 40, 50} {
		if e.db.Tombstones[hu(n)].Pending {
			t.Errorf("%d står stadig som ventende", n)
		}
	}
	for _, n := range []byte{13} {
		if !e.db.Tombstones[hu(n)].Pending {
			t.Errorf("%d skulle stadig vente", n)
		}
	}

	// Push ser papirkurven som sletninger; ingen af dem må sendes.
	x, err := e.cli.Export(e.ctx, e.db.LocalPath, e.password)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := kdbx.ParseExportFull(x)
	if err != nil {
		t.Fatal(err)
	}
	// Det eneste push må sende, er 41: den fulgte med gruppen 4 uden sin
	// egen sletning, så serveren har den stadig som levende. Alt andet har
	// serveren allerede, og må ikke sendes tilbage.
	var sends []string
	for _, d := range exp.Deletions {
		if !knownDeleted(e.db, d.UUID) && shouldPush(e.db.EntryStates, d.UUID, d.DeletedAt) {
			sends = append(sends, d.UUID)
		}
	}
	if !eq(sorted(sends), want(41)) {
		t.Errorf("push ville sende sletninger for %v, vil kun have 41", sends)
	}

	// Anden omgang: intet nyt at gøre, og intet må slettes for good.
	if _, changed, err := e.applyTombstones(); err != nil || changed {
		t.Fatalf("anden omgang: changed=%v err=%v", changed, err)
	}
	if node := exportTree(t, e).Nodes[hu(10)]; node == nil || !node.InRecycleBin {
		t.Error("10 skal stadig ligge i papirkurven, ikke være slettet helt")
	}

	// Brugeren omdøber den første "Dup" (12, som keepassxc-cli finder
	// først). Nu er den anden (13, med sletningen) entydig og slettes.
	cmd := exec.Command(e.cli.Binary(), "edit", "-q", "-t", "Dup2", e.db.LocalPath, "/Dup")
	cmd.Stdin = strings.NewReader(testPassword + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("edit: %v %s", err, out)
	}
	if _, _, err := e.applyTombstones(); err != nil {
		t.Fatal(err)
	}
	tree = exportTree(t, e)
	if node := tree.Nodes[hu(12)]; node == nil || node.InRecycleBin || node.Name != "Dup2" {
		t.Errorf("12 skulle være omdøbt og urørt: %+v", node)
	}
	if node := tree.Nodes[hu(13)]; node == nil || !node.InRecycleBin {
		t.Error("13 skulle nu ligge i papirkurven")
	}
	if e.db.Tombstones[hu(13)].Pending {
		t.Error("13 står stadig som ventende")
	}
}
