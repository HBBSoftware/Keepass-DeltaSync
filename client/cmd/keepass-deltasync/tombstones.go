// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"os"
	"sort"
	"time"

	"gitlab.com/Star95/keepass-deltasync/client/internal/config"
	"gitlab.com/Star95/keepass-deltasync/client/internal/kdbx"
)

// Udførsel af sletninger fra serveren (#8). `keepassxc-cli merge` udfører
// ikke sletninger: KeePassXC gør det kun i flettetilstanden Synchronize, som
// CLI'en ikke kan vælge. Klienten flytter derfor selv objekterne til
// papirkurven med rm/rmdir. Reglerne og begrundelsen står i
// docs/desktop-tombstones.md.

// tombstonePlan er resultatet af at holde de ventende sletninger op mod det
// lokale træ. Hver ventende UUID havner i præcis én af listerne.
type tombstonePlan struct {
	// remove er de objekter, der skal i papirkurven. Objekter under en gruppe
	// i remove er ikke med selv; de følger med gruppen.
	remove []*kdbx.Node
	// done er sletninger der allerede er udført: objektet findes ikke eller
	// ligger i papirkurven.
	done []string
	// keep er objekter ændret lokalt efter sletningen. Lokal ændring vinder:
	// sletningen glemmes, og objektet pushes igen.
	keep []string
	// covered er objekter under en gruppe i remove. De følger med gruppen og
	// markeres først som udført, når efterkontrollen har set dem forsvinde.
	covered []string
	// ambiguous er objekter keepassxc-cli ikke entydigt kan finde ud fra
	// stien (ens titler, tom titel). Slettes ikke; se beslutningen i
	// docs/desktop-tombstones.md.
	ambiguous []*kdbx.Node
}

// planTombstones afgør hvad der skal ske med hver ventende sletning.
// Den rører hverken fil eller tilstand.
// known er db.EntryStates: de objekter serveren har set fra denne enhed.
func planTombstones(tree *kdbx.Tree, tombs map[string]config.Tombstone, known map[string]string) tombstonePlan {
	var p tombstonePlan
	pending := make([]string, 0, len(tombs))
	for uuid, t := range tombs {
		if t.Pending {
			pending = append(pending, uuid)
		}
	}
	sort.Strings(pending)

	// Entries afgøres før grupper: en entry der bliver stående, tæller som
	// indhold når gruppen skal afgøres.
	kept := map[string]bool{}
	var groupCands []*kdbx.Node
	var entryCands []*kdbx.Node
	for _, uuid := range pending {
		n := tree.Nodes[uuid]
		switch {
		case n == nil, n.InRecycleBin:
			p.done = append(p.done, uuid)
			continue
		case n.IsRoot, n.IsRecycleBin:
			// Roden og papirkurven slettes aldrig; sletningen giver ingen mening.
			p.done = append(p.done, uuid)
			continue
		}
		if n.Touched().After(tombs[uuid].DeletedAtTime()) {
			p.keep = append(p.keep, uuid)
			kept[uuid] = true
			continue
		}
		if n.IsGroup {
			groupCands = append(groupCands, n)
		} else {
			entryCands = append(entryCands, n)
		}
	}

	// En gruppe tager sit indhold med i papirkurven, ligesom på den enhed der
	// slettede den. Kun NYT indhold holder den i live: noget der er ændret
	// efter gruppens sletning, eller som serveren aldrig har set (oprettet her
	// og ikke sendt endnu). Afsenderen sender ikke altid sletninger for
	// indholdet (ældre klienter, Android), så "alt har sin egen sletning" kan
	// ikke være kravet.
	//
	// Objekter der selv bliver stående (kept), er allerede afgjort ovenfor;
	// en forælder ser dem som nyt indhold, fordi de er ændret efter sletningen.
	var groups []*kdbx.Node
	for _, g := range groupCands {
		if hasNewContent(tree, g, tombs[g.UUID].DeletedAtTime(), tombs, kept, known) {
			p.keep = append(p.keep, g.UUID)
			kept[g.UUID] = true
			continue
		}
		groups = append(groups, g)
	}

	// Kun de øverste grupper køres med rmdir; alt under dem følger med. En
	// tvetydig gruppe dækker ikke sine børn — de forsøges for sig.
	covered := func(uuid string) bool {
		for _, g := range groups {
			if g.Addressable && g.UUID != uuid && tree.IsUnder(uuid, g.UUID) {
				return true
			}
		}
		return false
	}
	for _, n := range append(groups, entryCands...) {
		switch {
		case covered(n.UUID):
			p.covered = append(p.covered, n.UUID)
		case !n.Addressable:
			p.ambiguous = append(p.ambiguous, n)
		default:
			p.remove = append(p.remove, n)
		}
	}
	return p
}

// applyTombstones udfører de ventende sletninger i den lokale .kdbx og
// opdaterer db.Tombstones. Returnerer hvor mange sletninger der blev udført
// (inklusive dem der allerede var det), og om filen blev ændret.
//
// Fejl i keepassxc-cli for ét objekt stopper ikke resten; sletningen står
// bare tilbage og prøves igen. Kun hvis efterkontrollen viser, at noget ANDET
// end det planlagte er forsvundet, rulles hele omgangen tilbage fra backup.
func (e *runEnv) applyTombstones() (applied int, changed bool, err error) {
	if e.db.PendingTombstones() == 0 {
		return 0, false, nil
	}
	xmlBytes, err := e.cli.Export(e.ctx, e.db.LocalPath, e.password)
	if err != nil {
		return 0, false, fmt.Errorf("export for deletions: %w", err)
	}
	before, err := kdbx.ParseTree(xmlBytes)
	if err != nil {
		return 0, false, err
	}
	plan := planTombstones(before, e.db.Tombstones, e.db.EntryStates)

	for _, u := range plan.done {
		e.markTombstoneDone(u)
		applied++
	}
	for _, u := range plan.keep {
		// Lokal ændring vinder: push sender objektet igen (se Tombstone.Keep).
		t := e.db.Tombstones[u]
		t.Pending, t.Keep = false, true
		e.db.Tombstones[u] = t
		fmt.Fprintf(os.Stderr, "Not deleting %s: it was changed here after it was deleted elsewhere, or holds something new, so it is kept and sent again.\n", describeNode(before.Nodes[u]))
	}
	for _, n := range plan.ambiguous {
		fmt.Fprintf(os.Stderr, "warning: not deleting %s (%s): another item has the same path, or it has no name. "+
			"Rename it (or the other one) and the deletion is done at the next sync.\n", describeNode(n), n.UUID)
	}
	if len(plan.remove) == 0 {
		return applied, false, nil
	}

	backupPath := e.db.LocalPath + ".bak"
	if err := copyFile(e.db.LocalPath, backupPath); err != nil {
		return applied, false, fmt.Errorf("backup local kdbx: %w", err)
	}
	ran := 0
	for _, n := range plan.remove {
		var rerr error
		if n.IsGroup {
			rerr = e.cli.RemoveGroup(e.ctx, e.db.LocalPath, n.Path, e.password)
		} else {
			rerr = e.cli.Remove(e.ctx, e.db.LocalPath, n.Path, e.password)
		}
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not delete %s: %v (will retry)\n", describeNode(n), rerr)
			continue
		}
		ran++
	}
	if ran == 0 {
		_ = os.Remove(backupPath)
		return applied, false, nil
	}

	// Efterkontrol på UUID: det planlagte skal være væk eller i papirkurven,
	// og intet andet må være det.
	xmlAfter, err := e.cli.Export(e.ctx, e.db.LocalPath, e.password)
	if err != nil {
		return applied, true, fmt.Errorf("export after deletions (backup kept at %s): %w", backupPath, err)
	}
	after, err := kdbx.ParseTree(xmlAfter)
	if err != nil {
		return applied, true, fmt.Errorf("parse export after deletions (backup kept at %s): %w", backupPath, err)
	}
	if bad := unexpectedlyGone(before, after, plan.remove); bad != nil {
		if rerr := copyFile(backupPath, e.db.LocalPath); rerr != nil {
			return applied, true, fmt.Errorf("%s disappeared although it was not deleted elsewhere, AND restoring the backup failed (backup at %s): %w",
				describeNode(bad), backupPath, rerr)
		}
		_ = os.Remove(backupPath)
		return applied, false, fmt.Errorf("%s disappeared although it was not deleted elsewhere; the local database was restored from the backup and no deletions were done", describeNode(bad))
	}
	_ = os.Remove(backupPath)

	for _, n := range plan.remove {
		if gone(after, n.UUID) {
			e.markTombstoneDone(n.UUID)
			applied++
			// Alt der fulgte med en gruppe, og som selv havde en sletning.
			if n.IsGroup {
				for _, d := range before.Descendants(n.UUID) {
					if t, ok := e.db.Tombstones[d.UUID]; ok && t.Pending && gone(after, d.UUID) {
						e.markTombstoneDone(d.UUID)
						applied++
					}
				}
			}
		} else {
			fmt.Fprintf(os.Stderr, "warning: %s is still there after deleting it (will retry)\n", describeNode(n))
		}
	}
	return applied, true, nil
}

// hasNewContent fortæller om gruppen g rummer noget, der ikke skal med i
// papirkurven: ændret efter deletedAt, ukendt for serveren, eller papirkurven
// selv. Objekter med deres egen sletning fra serveren tæller ikke, medmindre
// de bliver stående.
func hasNewContent(tree *kdbx.Tree, g *kdbx.Node, deletedAt time.Time, tombs map[string]config.Tombstone, kept map[string]bool, known map[string]string) bool {
	for _, d := range tree.Descendants(g.UUID) {
		if d.IsRecycleBin {
			return true
		}
		if d.InRecycleBin {
			continue
		}
		if _, ok := tombs[d.UUID]; ok && !kept[d.UUID] {
			continue
		}
		if _, seen := known[d.UUID]; !seen || d.Touched().After(deletedAt) {
			return true
		}
	}
	return false
}

// unexpectedlyGone finder et objekt der var levende før og nu er væk eller i
// papirkurven, uden at være planlagt (selv eller via en gruppe). nil = alt ok.
func unexpectedlyGone(before, after *kdbx.Tree, removed []*kdbx.Node) *kdbx.Node {
	planned := map[string]bool{}
	for _, n := range removed {
		planned[n.UUID] = true
		if n.IsGroup {
			for _, d := range before.Descendants(n.UUID) {
				planned[d.UUID] = true
			}
		}
	}
	uuids := make([]string, 0, len(before.Nodes))
	for u := range before.Nodes {
		uuids = append(uuids, u)
	}
	sort.Strings(uuids)
	for _, u := range uuids {
		n := before.Nodes[u]
		if n.InRecycleBin || n.IsRecycleBin || planned[u] {
			continue
		}
		if gone(after, u) {
			return n
		}
	}
	return nil
}

// gone fortæller om uuid er væk fra træet eller ligger i papirkurven.
func gone(t *kdbx.Tree, uuid string) bool {
	n := t.Nodes[uuid]
	return n == nil || n.InRecycleBin
}

func (e *runEnv) markTombstoneDone(uuid string) {
	if t, ok := e.db.Tombstones[uuid]; ok {
		t.Pending = false
		e.db.Tombstones[uuid] = t
	}
}

func describeNode(n *kdbx.Node) string {
	if n == nil {
		return "an item"
	}
	kind := "entry"
	if n.IsGroup {
		kind = "group"
	}
	return fmt.Sprintf("%s %q", kind, n.Path)
}

// knownDeleted fortæller om serveren allerede har en sletning for uuid, som
// denne enhed har hentet. Push sender aldrig en sletning for sådan et objekt:
// det er netop det objekt, vi selv har lagt i papirkurven.
func knownDeleted(db *config.Database, uuid string) bool {
	t, ok := db.Tombstones[uuid]
	return ok && !t.Keep
}

// requeueResurrected sætter en udført sletning i kø igen, hvis objektet er
// dukket op uden for papirkurven uden at være ændret efter sletningen — fx
// fordi KeePassXC havde databasen åben og gemte sin gamle udgave oven i.
// Kaldes af push, som alligevel har eksporten.
func requeueResurrected(db *config.Database, uuid string, touched time.Time) bool {
	t, ok := db.Tombstones[uuid]
	if !ok || t.Pending || t.Keep || touched.After(t.DeletedAtTime()) {
		return false
	}
	t.Pending = true
	db.Tombstones[uuid] = t
	return true
}

// tombstoneHolds fortæller om objektet er slettet på serveren og ikke ændret
// lokalt siden. Så må push ikke sende det, heller ikke med --force: det ville
// genskabe det på alle enheder.
func tombstoneHolds(db *config.Database, uuid string, touched time.Time) bool {
	t, ok := db.Tombstones[uuid]
	return ok && !t.Keep && !touched.After(t.DeletedAtTime())
}

// keptAt returnerer tidspunktet et beholdt objekt skal sendes med som
// LocationChanged (nu), eller zero-time hvis det ikke er beholdt. Uden det
// ville enheder der har objektet i papirkurven, beholde det dér: KeePassXC
// flytter kun ved merge, når LocationChanged er nyere end deres egen.
func keptAt(db *config.Database, uuid string) time.Time {
	if t, ok := db.Tombstones[uuid]; ok && t.Keep {
		return time.Now().UTC().Truncate(time.Second)
	}
	return time.Time{}
}

// forgetTombstone glemmer sletningen for et objekt, der lige er pushet som
// levende: det er ændret lokalt efter sletningen, og ændringen vandt.
func forgetTombstone(db *config.Database, uuid string) {
	delete(db.Tombstones, uuid)
}

// withoutKnownDeleted fjerner de UUID'er serveren allerede har slettet.
func withoutKnownDeleted(db *config.Database, uuids []string) []string {
	if len(db.Tombstones) == 0 {
		return uuids
	}
	out := uuids[:0:0]
	for _, u := range uuids {
		if !knownDeleted(db, u) {
			out = append(out, u)
		}
	}
	return out
}

// runTombstones kører applyTombstones og melder fejl som advarsler: en
// sletning der ikke kan udføres nu, står tilbage og prøves igen, og må ikke
// stoppe resten af synkroniseringen.
func (e *runEnv) runTombstones() {
	if e.db.PendingTombstones() == 0 {
		return
	}
	applied, _, err := e.applyTombstones()
	e.tombsApplied += applied
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: deletions from other devices: %v\n", err)
	}
}

// pendingNote er tilføjelsen til opsummeringen, når sletninger venter.
func (e *runEnv) pendingNote() string {
	n := e.db.PendingTombstones()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" %d deletion(s) not applied yet; retried at the next sync.", n)
}

// recordOwnDeletion husker en sletning denne enhed selv har sendt, som
// udført. Så fanger requeueResurrected det, hvis objektet senere dukker op
// igen uden at være ændret: fx når en anden enhed beholder en gruppe med nyt
// indhold, og KeePassXC's merge flytter hele gruppen ud af papirkurven, også
// det indhold der var slettet.
func recordOwnDeletion(db *config.Database, uuid string, deletedAt time.Time) {
	if db.Tombstones == nil {
		db.Tombstones = make(map[string]config.Tombstone)
	}
	db.Tombstones[uuid] = config.Tombstone{DeletedAt: deletedAt.UTC().Format(time.RFC3339)}
}
