// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"gitlab.com/Star95/keepass-deltasync/client/internal/api"
	"gitlab.com/Star95/keepass-deltasync/client/internal/config"
	"gitlab.com/Star95/keepass-deltasync/client/internal/crypto"
	"gitlab.com/Star95/keepass-deltasync/client/internal/kdbx"
	"gitlab.com/Star95/keepass-deltasync/client/internal/kdbx/canonical"
	"gitlab.com/Star95/keepass-deltasync/client/internal/passwd"
)

// lastModificationTimeRe fanger entry'ens egen <LastModificationTime>. Vi
// erstatter altid den første forekomst — der ligger inde i <Times>-blokken
// FØR <History>, så efterfølgende historiske forekomster bevares uændret.
var lastModificationTimeRe = regexp.MustCompile(`<LastModificationTime>[^<]*</LastModificationTime>`)

// runEnv samler den shared state alle synkroniserings-kommandoer (pull/push/
// sync) skal bruge: API-klient, kdbx-CLI, config, masterpassword og deriverede
// nøgler. Bygges via setupEnv (one-shot CLI-kommandoer) eller
// newRunEnvBorrowed (daemon-loop, hvor keys ejes af caller).
//
// ownsKeys styrer om cleanup() zeroer password/masterKey/entryKey. One-shot-
// commands ejer keys; daemon låner dem fra sit ydre setup og må ikke zeroe
// dem mellem sync-cycles.
type runEnv struct {
	ctx       context.Context
	cancel    context.CancelFunc
	client    *api.Client
	cli       *kdbx.CLI
	cfg       *config.Config
	db        *config.Database
	password  []byte
	masterKey []byte
	entryKey  []byte
	ownsKeys  bool
	// quiet undertrykker per-cycle progress-prints ("Fetching...",
	// "Exporting...", "Found N entries...") til stderr. Warnings og errors
	// printes uanset. Daemon-loopet sætter quiet=true så hvert poll-tick
	// ikke spammer logs på no-op-syncs.
	quiet bool
	// fullPull får næste pullChanges til at hente alt fra seq 0 i stedet for
	// fra last_seq (`pull --full` / `sync --full`).
	fullPull bool
	// tombsApplied tæller sletninger fra serveren der er udført lokalt i
	// denne kørsel (pull og push), til opsummeringen (#8).
	tombsApplied int
}

// currentPullSchema er wire-formatets version set fra pull-siden. Hæves når
// en klient begynder at læse et felt ældre klienter smed væk, så enheder der
// pullede de entries med en gammel klient henter dem én gang til (#7).
//
//	1: custom ikonbilleder (1.10.4) og udløbsdato uden Expires (1.10.5)
//	2: sletninger, som desktop-klienten aldrig udførte (#8, 1.10.6)
const currentPullSchema = 2

// progressf skriver per-cycle progress til stderr, men no-op'er hvis quiet
// er sat. Warnings og errors må ikke bruge denne — de skal printes uanset.
func (e *runEnv) progressf(format string, args ...any) {
	if e.quiet {
		return
	}
	fmt.Fprintf(os.Stderr, format, args...)
}

// setupEnv resolverer config, database-binding, kdbx-cli, password og deriverede
// nøgler. Argon2id-derivationen tager ~200ms — vi gør det op-front så
// pull/push/sync alle kan bruge entryKey uden lazy-logik.
func setupEnv(name string, pwStdin bool, cliPath string, timeout time.Duration, prompt string) (*runEnv, error) {
	cfg, db, cli, err := loadDBAndCLI(name, cliPath)
	if err != nil {
		return nil, err
	}
	client := api.New(cfg.Server.URL)

	// Auto-upgrade legacy enheder (enrolled før v2) med X25519 keypair før
	// vi prompter for password. På den måde får brugeren ikke skrevet sit
	// masterpassword forgæves hvis netværket er nede.
	upgradeCtx, upgradeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	upErr := ensureDevicePublicKey(upgradeCtx, cfg, client)
	upgradeCancel()
	if upErr != nil {
		fmt.Fprintf(os.Stderr, "warning: auto-upgrade of device keypair failed (%v) — sharing features will not work until fixed\n", upErr)
	}

	// Slå role + wrapped_master_key op for denne database. For members
	// bruges wrapped_master_key til at unwrappe master_key i stedet for at
	// derivere fra password. Vi gør det FØR password-prompt så netværksfejl
	// ikke spilder brugerens tastearbejde.
	roleCtx, roleCancel := context.WithTimeout(context.Background(), 30*time.Second)
	serverDB, err := findServerDatabase(roleCtx, client, cfg.Server.DeviceToken, db.RemoteID)
	roleCancel()
	if err != nil {
		return nil, fmt.Errorf("lookup db role: %w", err)
	}

	password, err := passwd.Read(prompt, pwStdin)
	if err != nil {
		return nil, err
	}

	masterKey, entryKey, err := resolveMasterEntryKeys(password, serverDB.Role, db, serverDB.WrappedMasterKey, cfg.Server.DevicePrivateKey)
	if err != nil {
		passwd.Zero(password)
		return nil, err
	}

	env := newRunEnvBorrowed(context.Background(), cfg, db, cli, password, masterKey, entryKey, timeout)
	env.ownsKeys = true
	return env, nil
}

// findServerDatabase finder en database i serverens database-liste på remote_id.
// Bruges af setupEnv (og daemon) til at hente role + wrapped_master_key for en
// kendt lokal binding. Hvis serveren ikke har den (slettet, eller share blev
// trukket tilbage), returneres en klar fejl.
func findServerDatabase(ctx context.Context, client *api.Client, deviceToken, remoteID string) (*api.Database, error) {
	dbs, err := client.ListDatabases(ctx, deviceToken)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	for i := range dbs {
		if dbs[i].ID == remoteID {
			return &dbs[i], nil
		}
	}
	return nil, fmt.Errorf("database %s not found on server (deleted, or you lost access)", remoteID)
}

// resolveMasterEntryKeys returnerer entry-kryptering-keys for en database
// baseret pa rolle, og nægter hvis det ikke stemmer med hvad denne enhed ved
// om databasen (db.Role, db.KeyCheck).
//
// Rollen kommer fra serveren, og den afgør hvor nøglen kommer fra: for en
// owner Argon2id(password), for en member en wrapped_master_key som serveren
// også leverer. Uden kontrollen her kunne en kompromitteret server kalde en
// ejer for medlem — eller give et rigtigt medlem en ny wrapped key — og
// klienten ville kryptere alt nyt under en nøgle serveren kender.
//
// password er det LOKALE kdbx-password (til keepassxc-cli). For owners er
// det også masterpassword'et til Argon2id-derivation; for members er det
// uafhængigt — Bob har valgt sit eget password til sin lokale kopi.
//
// En binding fra før kontrollen fandtes, får sin rolle her ved første kørsel
// (tillid ved første brug). KeyCheck sættes ikke her, for et forkert indtastet
// password ville så blive husket som det rigtige; se recordKeyCheck.
func resolveMasterEntryKeys(password []byte, serverRole string, db *config.Database, wrappedKeyB64 *string, devicePriv []byte) (masterKey, entryKey []byte, err error) {
	role := serverRole
	if role == "" {
		role = "owner" // pre-v2 server
	}
	if db.Role != "" && db.Role != role {
		return nil, nil, fmt.Errorf("the server now says you are %s of %q, but this device set it up as %s. "+
			"Refusing to continue: a server that changes this can make the client encrypt under a key the server knows. "+
			"If the database really has changed hands, run `keepass-deltasync forget %s` and set it up again",
			role, db.Name, db.Role, db.Name)
	}
	masterKey, entryKey, err = keysForRole(password, role, db.RemoteID, wrappedKeyB64, devicePriv)
	if err != nil {
		return nil, nil, err
	}
	if db.KeyCheck != "" && !crypto.SameKeyCheck(db.KeyCheck, crypto.KeyCheck(entryKey)) {
		passwd.Zero(masterKey)
		passwd.Zero(entryKey)
		if role == "owner" {
			return nil, nil, fmt.Errorf("the master password does not give the key %q was set up with — is it the right password?", db.Name)
		}
		return nil, nil, fmt.Errorf("the key the server returned for %q is not the one this device has been using. "+
			"Refusing to continue: a server that swaps it can read everything synced from now on. "+
			"If the owner has really re-created the database key, run `keepass-deltasync forget %s` and `init-shared` again",
			db.Name, db.Name)
	}
	if db.Role == "" {
		db.Role = role
	}
	return masterKey, entryKey, nil
}

// recordKeyCheck husker entryKey's kontrolværdi, hvis vi ikke allerede har
// en. Kaldes kun når nøglen bevisligt er den rigtige.
func recordKeyCheck(db *config.Database, entryKey []byte) {
	if db.KeyCheck == "" {
		db.KeyCheck = crypto.KeyCheck(entryKey)
	}
}

// keysForRole udleder nøglerne for en given rolle uden at tjekke noget mod
// den lokale binding — det gør resolveMasterEntryKeys.
func keysForRole(password []byte, role, remoteID string, wrappedKeyB64 *string, devicePriv []byte) (masterKey, entryKey []byte, err error) {
	if role == "member" {
		if wrappedKeyB64 == nil {
			return nil, nil, errors.New("server reports member role but wrapped_master_key is missing — owner must re-share")
		}
		if len(devicePriv) == 0 {
			return nil, nil, errors.New("device private key not in config — re-enroll or run any other command first to auto-upgrade")
		}
		wrapped, err := base64.StdEncoding.DecodeString(*wrappedKeyB64)
		if err != nil {
			return nil, nil, fmt.Errorf("decode wrapped key: %w", err)
		}
		pub, err := crypto.PublicKeyFromPrivate(devicePriv)
		if err != nil {
			return nil, nil, fmt.Errorf("derive device public key: %w", err)
		}
		masterKey, err = crypto.UnwrapKey(wrapped, pub, devicePriv)
		if err != nil {
			return nil, nil, fmt.Errorf("unwrap master key: %w", err)
		}
		entryKey, err = crypto.DeriveEntryKey(masterKey, remoteID)
		if err != nil {
			passwd.Zero(masterKey)
			return nil, nil, fmt.Errorf("derive entry key: %w", err)
		}
		return masterKey, entryKey, nil
	}
	// owner (eller pre-v2 server der ikke har role).
	return deriveKeys(password, remoteID)
}

// loadDBAndCLI udfører den ikke-hemmelighedsbærende del af setup: config-load,
// db-lookup, path-check og kdbx-cli-detection. Genbruges af daemon, som har
// behov for at validere disse trin før den prompter masterpassword.
func loadDBAndCLI(name, cliPath string) (*config.Config, *config.Database, *kdbx.CLI, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, nil, err
	}
	if cfg.Server.URL == "" || cfg.Server.DeviceToken == "" {
		return nil, nil, nil, errors.New("not enrolled — run `keepass-deltasync enroll` first")
	}
	db := cfg.FindDatabase(name)
	if db == nil {
		return nil, nil, nil, fmt.Errorf("database %q not found in local config — run `keepass-deltasync init` first", name)
	}
	if db.LocalOnly() {
		return nil, nil, nil, errLocalOnly(name)
	}
	if _, err := os.Stat(db.LocalPath); err != nil {
		return nil, nil, nil, fmt.Errorf("local kdbx %s: %w", db.LocalPath, err)
	}
	cli, err := kdbx.NewCLI(cliPath)
	if err != nil {
		return nil, nil, nil, err
	}
	return cfg, db, cli, nil
}

// deriveKeys kører Argon2id master-key derivation + HKDF entry-key derivation.
// Caller ejer både password og de returnerede keys og skal zeroe dem.
func deriveKeys(password []byte, remoteID string) (masterKey, entryKey []byte, err error) {
	fmt.Fprintln(os.Stderr, "Deriving master key (Argon2id, ~200ms)...")
	masterKey, err = crypto.DeriveMasterKey(password, remoteID)
	if err != nil {
		return nil, nil, fmt.Errorf("derive master key: %w", err)
	}
	entryKey, err = crypto.DeriveEntryKey(masterKey, remoteID)
	if err != nil {
		passwd.Zero(masterKey)
		return nil, nil, fmt.Errorf("derive entry key: %w", err)
	}
	return masterKey, entryKey, nil
}

// newRunEnvBorrowed bygger en runEnv med eksterne keys (caller ejer). Bruges
// af daemon-loopet, der prompter password én gang og genbruger keys på tværs
// af mange sync-cycles. cleanup() vil ikke zero keys så længe ownsKeys er
// false (default). Parent-context lader daemon afbryde igangværende
// network/cli-calls ved shutdown.
func newRunEnvBorrowed(parent context.Context, cfg *config.Config, db *config.Database, cli *kdbx.CLI, password, masterKey, entryKey []byte, timeout time.Duration) *runEnv {
	ctx, cancel := context.WithTimeout(parent, timeout)
	return &runEnv{
		ctx:       ctx,
		cancel:    cancel,
		client:    api.New(cfg.Server.URL),
		cli:       cli,
		cfg:       cfg,
		db:        db,
		password:  password,
		masterKey: masterKey,
		entryKey:  entryKey,
	}
}

// cleanup frigør context-cancel og — hvis runEnv'en ejer sine keys — zeroer
// password/masterKey/entryKey. Daemon-cycles sætter ownsKeys=false så cleanup
// kun annullerer context.
func (e *runEnv) cleanup() {
	if e.cancel != nil {
		e.cancel()
	}
	if e.ownsKeys {
		passwd.Zero(e.password)
		passwd.Zero(e.masterKey)
		passwd.Zero(e.entryKey)
	}
}

// pullChanges henter alle entries fra serveren siden db.LastSeq, dekrypterer
// dem, og merger ind i den lokale .kdbx via en staging-kdbx. Returnerer det
// nye current_seq fra serveren samt antal entries og tombstones merget.
// Caller'en gemmer config selv.
func (e *runEnv) pullChanges() (newSeq int64, merged, deletionCount int, err error) {
	since := e.db.LastSeq
	switch {
	case since == 0:
		// Første pull efter init/bind henter alt alligevel.
	case e.fullPull:
		e.progressf("Fetching every entry again (full pull)...\n")
		since = 0
	case e.db.PullSchema < currentPullSchema:
		// Altid synlig (også i daemonen): den tager længere tid end normalt.
		fmt.Fprintf(os.Stderr, "Fetching every entry of %s again once, to pick up what an older client version skipped (custom icon images, deletions made on other devices).\n", e.db.Name)
		since = 0
	}
	newSeq, merged, deletionCount, err = e.pullSince(since)
	if err == nil {
		e.db.PullSchema = currentPullSchema
	}
	return newSeq, merged, deletionCount, err
}

// pullSince er selve pullet fra et givent seq; se pullChanges.
func (e *runEnv) pullSince(since int64) (newSeq int64, merged, deletionCount int, err error) {
	e.progressf("Fetching changes since seq=%d...\n", since)
	changes, err := e.client.GetChanges(e.ctx, e.cfg.Server.DeviceToken, e.db.RemoteID, since, true)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("GET /changes: %w", err)
	}
	e.progressf("Server has current_seq=%d, %d new entries.\n", changes.CurrentSeq, len(changes.Entries))

	if len(changes.Entries) == 0 {
		return changes.CurrentSeq, 0, 0, nil
	}

	var entries []kdbx.StagingEntry
	var groups []kdbx.StagingGroup
	var deletions []kdbx.StagingDeletion
	for _, c := range changes.Entries {
		blob, derr := base64.StdEncoding.DecodeString(c.Blob)
		if derr != nil {
			return 0, 0, 0, fmt.Errorf("object %s: server blob not valid base64: %w", c.UUID, derr)
		}
		modAt, terr := time.Parse(time.RFC3339, c.ModifiedAt)
		if terr != nil {
			return 0, 0, 0, fmt.Errorf("object %s: parse modified_at: %w", c.UUID, terr)
		}
		// Optag server's modified_at som "vi har set denne version" så
		// push-delta næste sync ikke re-pusher det pullede objekt.
		//
		// KUN fremad: push registrerer laterTime(ModifiedAt, LocationChanged)
		// for at fange flytninger, mens serveren kun kender ModifiedAt. Et
		// ubetinget skriv her ville rulle en flyttet entry's state tilbage til
		// ModifiedAt, hvorefter push-tjekket sagde ja igen — og entry'en
		// re-pushede for evigt.
		e.db.RecordEntryStateIfNewer(c.UUID, modAt.UTC().Format("2006-01-02T15:04:05Z"))

		// Tombstones (entry ELLER gruppe) → DeletedObjects i staging, så
		// mergeGroupTree ikke genskaber slettede grupper.
		//
		// Merge udfører dem dog ikke (#8): kun i Synchronize-tilstand, som
		// keepassxc-cli ikke kan vælge. De registreres derfor også i
		// db.Tombstones, og applyTombstones udfører dem efter merge.
		if c.Deleted {
			deletions = append(deletions, kdbx.StagingDeletion{UUID: c.UUID, DeletedAt: modAt})
			e.db.AddTombstone(c.UUID, modAt)
			continue
		}
		// En levende version af et slettet objekt: det er gendannet på
		// serveren (restore). Glem sletningen.
		delete(e.db.Tombstones, c.UUID)
		if c.Kind == 2 {
			g, gerr := decryptToGroup(e.entryKey, blob, c.UUID, modAt)
			if gerr != nil {
				return 0, 0, 0, gerr
			}
			groups = append(groups, g)
			continue
		}
		fragment, parent, icon, derr := decryptToFragmentWithParent(e.entryKey, blob, c.UUID, modAt)
		if derr != nil {
			return 0, 0, 0, derr
		}
		entries = append(entries, kdbx.StagingEntry{
			UUID:        c.UUID,
			Fragment:    fragment,
			ModifiedAt:  modAt,
			ParentGroup: parent,
			Icon:        icon,
		})
	}
	e.progressf("Decrypted %d entries, %d groups (+ %d tombstones).\n", len(entries), len(groups), len(deletions))
	// Mindst én blob fra serveren lod sig dekryptere (AEAD-tag'et holdt), så
	// nøglen er bevisligt den rigtige. Husk den, så en senere ombytning opdages.
	if len(entries)+len(groups) > 0 {
		recordKeyCheck(e.db, e.entryKey)
	}

	// Find lokal Root-gruppes UUID, så staging-merge lander nye entries
	// direkte i Root i stedet for at oprette en "deltasync"-undergruppe.
	// Kræver en ekstra kdbx-export (~200ms), men kun når der faktisk er
	// noget at merge.
	localXML, err := e.cli.Export(e.ctx, e.db.LocalPath, e.password)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("export local for root uuid: %w", err)
	}
	rootUUID, err := kdbx.RootGroupUUID(localXML)
	if err != nil {
		// Defensiv: hvis vi ikke kan finde Root UUID, falder vi tilbage
		// til en random staging-gruppe (= gammel deltasync-undergruppe-
		// adfærd). Bedre noget der virker end en hård fejl.
		fmt.Fprintf(os.Stderr, "warning: could not extract root UUID (%v); falling back to deltasync subgroup\n", err)
		rootUUID = ""
	}

	// Delta-pullet indeholder KUN de grupper der er ÆNDRET siden last_seq.
	// BuildStagingXMLWithGroups omskriver referencer til grupper den ikke
	// kender til Root, så en entry hvis forældregruppe var uændret ville blive
	// flyttet op i roden af merge. Suppler derfor med hele det lokale
	// gruppetræ; localXML er allerede eksporteret ovenfor, så det koster ingen
	// ekstra kdbx-runde.
	_, localGroups, _, lerr := kdbx.ParseExport(localXML)
	if lerr != nil {
		return 0, 0, 0, fmt.Errorf("parse local export for group tree: %w", lerr)
	}
	groups = mergeGroupTree(localGroups, groups, deletions)

	stagingXML, err := kdbx.BuildStagingXMLWithGroups(entries, groups, deletions, rootUUID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("build staging xml: %w", err)
	}
	// De hentede poster i klartekst. De rører aldrig disken (ImportXML), og
	// bufferen nulstilles når vi er færdige.
	defer passwd.Zero(stagingXML)

	tmpDir, err := os.MkdirTemp("", "kdsync-pull-*")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("mkdir temp: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tmpKDBX := filepath.Join(tmpDir, "staging.kdbx")

	e.progressf("Building staging kdbx...\n")
	if err := e.cli.ImportXML(e.ctx, stagingXML, tmpDir, tmpKDBX, e.password); err != nil {
		return 0, 0, 0, err
	}

	backupPath := e.db.LocalPath + ".bak"
	if err := copyFile(e.db.LocalPath, backupPath); err != nil {
		return 0, 0, 0, fmt.Errorf("backup local kdbx: %w", err)
	}

	e.progressf("Merging staging into local kdbx...\n")
	if err := e.cli.Merge(e.ctx, e.db.LocalPath, tmpKDBX, e.password); err != nil {
		if restoreErr := copyFile(backupPath, e.db.LocalPath); restoreErr != nil {
			return 0, 0, 0, fmt.Errorf("merge failed AND restore failed (backup at %s): merge=%v, restore=%w", backupPath, err, restoreErr)
		}
		return 0, 0, 0, fmt.Errorf("merge failed (local restored from backup): %w", err)
	}

	if err := os.Remove(backupPath); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not delete backup %s: %v\n", backupPath, err)
	}

	// En tombstone vi lige har merget ind er autoritativ viden om at objektet
	// er væk. Uden dette ville gruppen blive stående i KnownGroups, forsvinde
	// fra næste eksport, og dermed ligne en gruppe der er forsvundet uden spor
	// — hvilket både genudsender sletningen og fodrer sikkerhedsspærren med
	// falske mistanker, indtil den til sidst nægtede at slette noget som helst.
	e.db.KnownGroups = pruneKnownGroups(e.db.KnownGroups, deletions)

	// Merge er lykkedes og seq skal videre, uanset hvad: en sletning der ikke
	// kan udføres nu, står i db.Tombstones og prøves igen.
	e.runTombstones()

	return changes.CurrentSeq, len(entries), len(deletions), nil
}

// pruneKnownGroups fjerner de UUID'er der lige er blevet tombstonet fra det
// kendte gruppesæt. deletions dækker både entries og grupper (fælles
// UUID-rum); at fjerne en entry-UUID der aldrig var i sættet er et no-op.
func pruneKnownGroups(known []string, deletions []kdbx.StagingDeletion) []string {
	if len(known) == 0 || len(deletions) == 0 {
		return known
	}
	gone := make(map[string]bool, len(deletions))
	for _, d := range deletions {
		gone[d.UUID] = true
	}
	out := make([]string, 0, len(known))
	for _, uuid := range known {
		if !gone[uuid] {
			out = append(out, uuid)
		}
	}
	return out
}

// mergeGroupTree kombinerer det lokale gruppetræ med de grupper der kom med i
// delta-pullet, så staging-builderen kan genskabe hele stien ned til hver
// pullet entry. Delta vinder pr. UUID — dér ligger navne- og flytte-ændringer
// fra andre enheder — men søgeflaget bæres videre fra den lokale gruppe, fordi
// wire-formatet (canonical.Group) ikke kender det.
//
// Grupper der tombstones i samme pull udelades, så de ikke genopstår i træet.
func mergeGroupTree(local []kdbx.Group, delta []kdbx.StagingGroup, deletions []kdbx.StagingDeletion) []kdbx.StagingGroup {
	tombstoned := make(map[string]bool, len(deletions))
	for _, d := range deletions {
		tombstoned[d.UUID] = true
	}
	localByUUID := make(map[string]kdbx.Group, len(local))
	for _, g := range local {
		localByUUID[g.UUID] = g
	}

	out := make([]kdbx.StagingGroup, 0, len(local)+len(delta))
	seen := make(map[string]bool, len(delta))
	for _, g := range delta {
		if tombstoned[g.UUID] {
			continue
		}
		if lg, ok := localByUUID[g.UUID]; ok && g.EnableSearching == nil {
			g.EnableSearching = lg.EnableSearching
		}
		seen[g.UUID] = true
		out = append(out, g)
	}
	for _, g := range local {
		if seen[g.UUID] || tombstoned[g.UUID] {
			continue
		}
		out = append(out, kdbx.StagingGroup{
			UUID:            g.UUID,
			ParentUUID:      g.ParentUUID,
			Name:            g.Name,
			Notes:           g.Notes,
			IconID:          g.IconID,
			CustomIconUUID:  g.CustomIconUUID,
			CreatedAt:       g.CreatedAt,
			ModifiedAt:      g.ModifiedAt,
			LocationChanged: g.LocationChanged,
			EnableSearching: g.EnableSearching,
		})
	}
	return out
}

// doomedGroups sammenholder de grupper vi kendte fra sidste sync med det
// eksporten viser nu. Returnerer dem der skal tombstones, og hvor mange af dem
// der forsvandt UDEN spor — dvs. hverken findes i træet eller i papirkurven.
//
// Skelnen er hele grundlaget for sikkerhedsspærren: en gruppe der ligger i
// papirkurven er positivt bevis for en brugerhandling, mens en gruppe der bare
// er væk lige så godt kan skyldes at vi kigger på den forkerte fil.
func doomedGroups(known []string, current map[string]bool, trashedList []string) (doomed []string, unexplained int) {
	trashed := make(map[string]bool, len(trashedList))
	for _, t := range trashedList {
		trashed[t] = true
	}
	for _, uuid := range known {
		if current[uuid] {
			continue
		}
		doomed = append(doomed, uuid)
		if !trashed[uuid] {
			unexplained++
		}
	}
	return doomed, unexplained
}

// refuseGroupDeletion afgør om et gruppe-slette-sæt er så stort at det bør
// afvises frem for udført. Under gulvet er det normalt oprydningsarbejde; over
// gulvet OG over procentdelen af det kendte sæt ligner det et symptom.
//
// doomed er kun de UFORKLAREDE sletninger — grupper der er forsvundet fra
// eksporten uden at kunne findes i papirkurven. Ligger gruppen i papirkurven,
// har vi positivt bevis for at brugeren slettede den, og så er selv en meget
// stor oprydning legitim. Det er den samme skelnen som for entries: en entry
// tombstones kun fordi vi kan SE den i papirkurven, aldrig fordi den mangler.
func refuseGroupDeletion(doomed, known int) bool {
	if doomed <= groupDeleteFloor {
		return false
	}
	return doomed*100 > known*groupDeletePercent
}

// Tærskler for sikkerhedsspærren mod massesletning af grupper (se pushChanges).
// Under gulvet sletter vi altid — at fjerne en håndfuld grupper er normalt
// arbejde. Over gulvet OG over procentdelen nægter vi.
const (
	groupDeleteFloor   = 5
	groupDeletePercent = 25
)

// pushChanges eksporterer den lokale .kdbx via keepassxc-cli, parser entries
// og deletions, og uploader dem til serveren. Filteret er pr.-entry: en entry
// pushes hvis dens mtime er nyere end den seneste i db.EntryStates (eller
// hvis den slet ikke er i map'en). Med force=true ignoreres map'en og alt
// pushes (initial-sync / recovery use case).
//
// Returnerer også maxSeq — den højeste server_seq returneret af nogen PUT
// eller DELETE i denne kørsel (0 hvis intet blev pushet). Caller'en kan
// avancere db.LastSeq forbi denne værdi, så vores egne pushes ikke pulles
// tilbage ved næste sync.
func (e *runEnv) pushChanges(force bool) (pushed, deleted int, maxSeq int64, err error) {
	// Sletninger der ventede (tvetydig sti, fejl), prøves igen før eksporten,
	// så eksporten ser resultatet.
	e.runTombstones()

	e.progressf("Exporting kdbx via keepassxc-cli...\n")
	xmlBytes, err := e.cli.Export(e.ctx, e.db.LocalPath, e.password)
	if err != nil {
		return 0, 0, 0, err
	}

	exp, err := kdbx.ParseExportFull(xmlBytes)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("parse export: %w", err)
	}
	entries, groups, deletions := exp.Entries, exp.Groups, exp.Deletions
	requeued := 0

	if force {
		e.progressf("Pushing all %d groups + %d entries + %d tombstones (force).\n", len(groups), len(entries), len(deletions))
	} else {
		e.progressf("Found %d groups + %d entries + %d tombstones; checking per-object tracking...\n", len(groups), len(entries), len(deletions))
	}

	// Engangs-gensendelse af alt med et custom ikon (#5): før 1.10.4 nåede
	// kun referencen serveren, så andre enheder fik aldrig billedet til de
	// entries der ikke er ændret siden. Uændret mtime — serveren tager imod
	// en ny version uanset, og pull ser bare samme tidspunkt igen.
	backfillIcons := !e.db.IconsSynced
	if backfillIcons {
		n := 0
		for _, g := range groups {
			if iconFor(g.CustomIconUUID, exp.Icons) != nil {
				n++
			}
		}
		for _, en := range entries {
			if entryHasIcon(en.Fragment, exp.Icons) {
				n++
			}
		}
		if n > 0 {
			e.progressf("Sending %d entries and groups again with their custom icon images (one-time).\n", n)
		}
	}

	// Grupper først, så parent-grupper findes på serveren før entries der
	// peger på dem (selv om desktop-pull rebuilder hele træet på én gang).
	for _, g := range groups {
		// Som for entries: en flytning af gruppen bumper LocationChanged,
		// ikke ModifiedAt — brug den seneste som push-trigger.
		gTrigger := laterTime(g.ModifiedAt, g.LocationChanged)
		if requeueResurrected(e.db, g.UUID, gTrigger) {
			requeued++
		}
		if tombstoneHolds(e.db, g.UUID, gTrigger) {
			continue // slettet på serveren og ikke ændret siden; heller ikke med force
		}
		kept := keptAt(e.db, g.UUID)
		if !kept.IsZero() {
			g.LocationChanged = kept
			gTrigger = kept
		}
		resend := backfillIcons && iconFor(g.CustomIconUUID, exp.Icons) != nil
		if !force && !resend && kept.IsZero() && !shouldPush(e.db.EntryStates, g.UUID, gTrigger) {
			continue
		}
		blob, gerr := encodeGroupToBlob(e.entryKey, g, exp.Icons)
		if gerr != nil {
			return pushed, deleted, maxSeq, gerr
		}
		resp, perr := e.client.PutGroup(e.ctx, e.cfg.Server.DeviceToken, e.db.RemoteID, g.UUID, blob, g.ModifiedAt)
		if perr != nil {
			return pushed, deleted, maxSeq, fmt.Errorf("PUT group %s: %w", g.UUID, perr)
		}
		if resp.Seq > maxSeq {
			maxSeq = resp.Seq
		}
		e.db.RecordEntryState(g.UUID, gTrigger.UTC().Format("2006-01-02T15:04:05Z"))
		forgetTombstone(e.db, g.UUID)
		pushed++
	}

	// Push-side gruppe-sletning: en gruppe der var kendt fra en tidligere sync
	// men ikke længere findes lokalt (slettet eller flyttet til papirkurv)
	// tombstones på serveren. Ellers ville den efterlade en tom gruppe-shell på
	// andre enheder. Kører uanset --force (strukturel diff, ikke mtime-tracking).
	currentGroups := make(map[string]bool, len(groups))
	for _, g := range groups {
		currentGroups[g.UUID] = true
	}
	doomed, unexplained := doomedGroups(e.db.KnownGroups, currentGroups, exp.TrashedGroups)
	// Grupper serveren allerede har slettet, er dem vi selv har lagt i
	// papirkurven: send ikke sletningen tilbage (#8).
	doomed = withoutKnownDeleted(e.db, doomed)

	// Sikkerhedsspærre. En eksport der pludselig mangler størstedelen af de
	// kendte grupper UDEN at de ligger i papirkurven er næsten altid et
	// symptom — en mislykket merge der har rullet en gammel backup ind, en
	// halvskrevet fil, eller en config der peger på den forkerte database —
	// ikke at brugeren har slettet dem alle på én gang. Tombstones propagerer til hver eneste enhed og er dyre at
	// fortryde, så her nægter vi og lader mennesket afgøre det.
	if refuseGroupDeletion(unexplained, len(e.db.KnownGroups)) {
		fmt.Fprintf(os.Stderr,
			"warning: %d of %d known groups vanished without a trace from %s — refusing to delete them on the server.\n"+
				"  This usually means the local database is not what it should be (failed merge, restored\n"+
				"  backup, wrong file). No groups were deleted; nothing else in this sync is affected.\n",
			unexplained, len(e.db.KnownGroups), e.db.LocalPath)
		// KnownGroups bevares med vilje: overskrev vi den med det (formentlig
		// afkortede) aktuelle sæt, ville beviset være væk næste gang.
		doomed = nil
	} else {
		delTime := time.Now().UTC()
		for _, known := range doomed {
			resp, derr := e.client.DeleteGroup(e.ctx, e.cfg.Server.DeviceToken, e.db.RemoteID, known, nil, delTime)
			if derr != nil {
				return pushed, deleted, maxSeq, fmt.Errorf("DELETE group %s: %w", known, derr)
			}
			recordOwnDeletion(e.db, known, delTime)
			if resp.Seq > maxSeq {
				maxSeq = resp.Seq
			}
			deleted++
		}
		// Opdater det kendte gruppe-sæt til de aktuelle (sorteret for stabil config).
		e.db.KnownGroups = sortedStrings(currentGroups)
	}

	for _, en := range entries {
		// Flyt-detektion: en flytning mellem grupper bumper LocationChanged,
		// ikke nødvendigvis ModifiedAt — brug den seneste som push-trigger.
		trigger := laterTime(en.ModifiedAt, en.LocationChanged)
		if requeueResurrected(e.db, en.UUID, trigger) {
			requeued++
		}
		if tombstoneHolds(e.db, en.UUID, trigger) {
			continue // slettet på serveren og ikke ændret siden; heller ikke med force
		}
		kept := keptAt(e.db, en.UUID)
		if !kept.IsZero() {
			trigger = kept
		}
		resend := backfillIcons && entryHasIcon(en.Fragment, exp.Icons)
		if !force && !resend && kept.IsZero() && !shouldPush(e.db.EntryStates, en.UUID, trigger) {
			continue
		}
		blob, eerr := encodeFragmentToBlobAt(e.entryKey, en.UUID, en.ParentGroupUUID, en.Fragment, exp.Icons, kept)
		if eerr != nil {
			return pushed, deleted, maxSeq, eerr
		}
		resp, perr := e.client.PutEntry(e.ctx, e.cfg.Server.DeviceToken, e.db.RemoteID, en.UUID, blob, en.ModifiedAt)
		if perr != nil {
			return pushed, deleted, maxSeq, fmt.Errorf("PUT entry %s: %w", en.UUID, perr)
		}
		if resp.Seq > maxSeq {
			maxSeq = resp.Seq
		}
		e.db.RecordEntryState(en.UUID, trigger.UTC().Format("2006-01-02T15:04:05Z"))
		forgetTombstone(e.db, en.UUID)
		pushed++
	}

	for _, d := range deletions {
		// Serveren har allerede sletningen; objektet ligger i papirkurven
		// fordi vi selv lagde det der. Gælder også med force (#8).
		if knownDeleted(e.db, d.UUID) {
			continue
		}
		if !force && !shouldPush(e.db.EntryStates, d.UUID, d.DeletedAt) {
			continue
		}
		resp, derr := e.client.DeleteEntry(e.ctx, e.cfg.Server.DeviceToken, e.db.RemoteID, d.UUID, nil, d.DeletedAt)
		if derr != nil {
			return pushed, deleted, maxSeq, fmt.Errorf("DELETE entry %s: %w", d.UUID, derr)
		}
		if resp.Seq > maxSeq {
			maxSeq = resp.Seq
		}
		e.db.RecordEntryState(d.UUID, d.DeletedAt.UTC().Format("2006-01-02T15:04:05Z"))
		recordOwnDeletion(e.db, d.UUID, d.DeletedAt)
		deleted++
	}

	e.db.IconsSynced = true

	// Slettede objekter der er dukket op igen: læg dem i papirkurven nu.
	// Daemonen pusher kun når filen er ændret, så ventede vi til næste
	// runde, kunne de blive liggende til brugeren gemmer noget.
	if requeued > 0 {
		e.runTombstones()
	}
	return pushed, deleted, maxSeq, nil
}

// entryHasIcon fortæller om en entry har et custom ikon hvis billede findes
// lokalt — dvs. om en gensendelse vil have noget nyt at give videre.
func entryHasIcon(fragment []byte, icons map[string]kdbx.CustomIcon) bool {
	if len(icons) == 0 || !bytes.Contains(fragment, []byte("<CustomIconUUID>")) {
		return false
	}
	ce, err := canonical.FromInnerXML(fragment)
	if err != nil {
		return false
	}
	return iconFor(ce.CustomIconUUID, icons) != nil
}

// shouldPush returnerer true hvis entry'en skal pushes til serveren — dvs.
// vi har ingen recorded state, eller vores recorded mtime er strengt før
// entry'ens nuværende mtime.
func shouldPush(states map[string]string, uuid string, currentMtime time.Time) bool {
	recorded, ok := states[uuid]
	if !ok {
		return true
	}
	recordedT, err := time.Parse(time.RFC3339, recorded)
	if err != nil {
		// Korrupt state-værdi: behandl som "aldrig pushet" så vi recovers
		// ved at re-pushe entry'en og overskrive den dårlige værdi.
		return true
	}
	return recordedT.Before(currentMtime)
}

// encodeFragmentToBlob konverterer et keepassxc-cli InnerXML-fragment til en
// krypteret canonical-blob klar til upload (v3 wire-format). Parser fragmentet
// til canonical.Entry, marshaller til JSON med format-byte-prefix, og krypterer
// resultatet. Fejlmeddelelser inkluderer entry-UUID for at gøre push-fejl
// debugbare.
func encodeFragmentToBlob(entryKey []byte, uuid, parentGroup string, fragment []byte, icons map[string]kdbx.CustomIcon) ([]byte, error) {
	return encodeFragmentToBlobAt(entryKey, uuid, parentGroup, fragment, icons, time.Time{})
}

// encodeFragmentToBlobAt er encodeFragmentToBlob, men sætter LocationChanged
// til locationChanged, når den ikke er zero (et beholdt objekt, se keptAt).
func encodeFragmentToBlobAt(entryKey []byte, uuid, parentGroup string, fragment []byte, icons map[string]kdbx.CustomIcon, locationChanged time.Time) ([]byte, error) {
	ce, err := canonical.FromInnerXML(fragment)
	if err != nil {
		return nil, fmt.Errorf("entry %s: parse fragment: %w", uuid, err)
	}
	if !locationChanged.IsZero() {
		ce.Times.LocationChanged = locationChanged
	}
	// v4: bær entry'ens gruppe-placering med i blob'en (tom = Root-sentinel).
	ce.ParentGroup = parentGroup
	ce.CustomIcon = iconFor(ce.CustomIconUUID, icons)
	plaintext, err := canonical.EncodeCanonical(ce)
	if err != nil {
		return nil, fmt.Errorf("entry %s: encode canonical: %w", uuid, err)
	}
	blob, err := crypto.EncryptBlob(entryKey, plaintext)
	if err != nil {
		return nil, fmt.Errorf("entry %s: encrypt: %w", uuid, err)
	}
	return blob, nil
}

// encodeGroupToBlob konverterer en kdbx.Group til en krypteret canonical
// group-blob (envelope 0x02) klar til PUT /groups (v4 group-sync).
func encodeGroupToBlob(entryKey []byte, g kdbx.Group, icons map[string]kdbx.CustomIcon) ([]byte, error) {
	cg := &canonical.Group{
		UUID:           g.UUID,
		Name:           g.Name,
		Notes:          g.Notes,
		ParentGroup:    g.ParentUUID,
		IconID:         g.IconID,
		CustomIconUUID: g.CustomIconUUID,
		CustomIcon:     iconFor(g.CustomIconUUID, icons),
		Times: canonical.Times{
			Created:         g.CreatedAt,
			Modified:        g.ModifiedAt,
			LocationChanged: g.LocationChanged,
		},
	}
	plaintext, err := canonical.EncodeGroup(cg)
	if err != nil {
		return nil, fmt.Errorf("group %s: encode canonical: %w", g.UUID, err)
	}
	blob, err := crypto.EncryptBlob(entryKey, plaintext)
	if err != nil {
		return nil, fmt.Errorf("group %s: encrypt: %w", g.UUID, err)
	}
	return blob, nil
}

// laterTime returnerer det seneste af to tidsstempler. Bruges til push-delta:
// en entry-flytning bumper LocationChanged, ikke ModifiedAt, så vi skal pushe
// hvis nogen af dem er nyere end sidst sete.
func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// sortedStrings returnerer set'ets nøgler sorteret — for stabil config-output
// (undgår spurious diffs i config.toml mellem syncs).
func sortedStrings(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// decryptToFragment dekrypterer en server-blob og returnerer InnerXML-fragmentet
// klar til staging. Håndterer dual-read mellem legacy XML (v1, byte 0 == '<') og
// canonical (v3, byte 0 == 0x01) under migrations-perioden.
//
// modAt er server's mtime for denne entry-version — vi forcerer altid entry'ens
// interne LastModificationTime til denne værdi så keepassxc-cli's merge picker
// den rigtige version (server's mtime stiger ved restore selv om indholdet er
// gammelt; uden override ville merge afvise det).
func decryptToFragment(entryKey, blob []byte, uuid string, modAt time.Time) ([]byte, *kdbx.CustomIcon, error) {
	fragment, _, icon, err := decryptToFragmentWithParent(entryKey, blob, uuid, modAt)
	return fragment, icon, err
}

// decryptToFragmentWithParent er som decryptToFragment, men returnerer også
// entry'ens parent_group ("" for legacy-blobs eller Root) til v4 staging-
// rebuild.
func decryptToFragmentWithParent(entryKey, blob []byte, uuid string, modAt time.Time) ([]byte, string, *kdbx.CustomIcon, error) {
	plaintext, err := crypto.DecryptBlob(entryKey, blob)
	if err != nil {
		return nil, "", nil, fmt.Errorf("entry %s: decrypt failed — wrong masterpassword? %w", uuid, err)
	}

	switch canonical.DetectFormat(plaintext) {
	case canonical.FormatCanonical:
		ce, err := canonical.DecodeCanonical(plaintext)
		if err != nil {
			return nil, "", nil, fmt.Errorf("entry %s: decode canonical: %w", uuid, err)
		}
		ce.Times.Modified = modAt
		fragment, err := canonical.ToInnerXML(ce)
		if err != nil {
			return nil, "", nil, fmt.Errorf("entry %s: emit innerxml: %w", uuid, err)
		}
		return fragment, ce.ParentGroup, stagingIcon(ce.CustomIconUUID, ce.CustomIcon), nil

	case canonical.FormatLegacyXML:
		return rewriteLastModificationTime(plaintext, modAt), "", nil, nil

	default:
		if len(plaintext) == 0 {
			return nil, "", nil, fmt.Errorf("entry %s: empty plaintext after decrypt", uuid)
		}
		return nil, "", nil, fmt.Errorf("entry %s: unrecognized blob format byte 0x%02x", uuid, plaintext[0])
	}
}

// iconFor slår billedet bag en CustomIconUUID op i den lokale eksport, til
// push. nil hvis entry'en ikke har et custom ikon, eller billedet mangler
// lokalt — så sendes referencen alene, som før.
func iconFor(uuid string, icons map[string]kdbx.CustomIcon) *canonical.CustomIcon {
	if uuid == "" {
		return nil
	}
	ic, ok := icons[uuid]
	if !ok || len(ic.Data) == 0 {
		return nil
	}
	out := &canonical.CustomIcon{Data: ic.Data, Name: ic.Name}
	if !ic.Modified.IsZero() {
		m := ic.Modified.UTC()
		out.Modified = &m
	}
	return out
}

// stagingIcon er iconFor's modstykke ved pull: billedet fra blob'en, klar
// til staging-databasens <Meta><CustomIcons>.
func stagingIcon(uuid string, ic *canonical.CustomIcon) *kdbx.CustomIcon {
	if uuid == "" || ic == nil || len(ic.Data) == 0 {
		return nil
	}
	out := &kdbx.CustomIcon{UUID: uuid, Data: ic.Data, Name: ic.Name}
	if ic.Modified != nil {
		out.Modified = *ic.Modified
	}
	return out
}

// decryptToGroup dekrypterer en gruppe-blob (envelope 0x02) og mapper den til
// en kdbx.StagingGroup klar til træ-rebuild (v4 group-sync).
func decryptToGroup(entryKey, blob []byte, uuid string, modAt time.Time) (kdbx.StagingGroup, error) {
	plaintext, err := crypto.DecryptBlob(entryKey, blob)
	if err != nil {
		return kdbx.StagingGroup{}, fmt.Errorf("group %s: decrypt failed — wrong masterpassword? %w", uuid, err)
	}
	if canonical.DetectFormat(plaintext) != canonical.FormatGroup {
		return kdbx.StagingGroup{}, fmt.Errorf("group %s: blob is not a canonical group", uuid)
	}
	cg, err := canonical.DecodeGroup(plaintext)
	if err != nil {
		return kdbx.StagingGroup{}, fmt.Errorf("group %s: decode: %w", uuid, err)
	}
	return kdbx.StagingGroup{
		UUID:            cg.UUID,
		ParentUUID:      cg.ParentGroup,
		Name:            cg.Name,
		Notes:           cg.Notes,
		IconID:          cg.IconID,
		CustomIconUUID:  cg.CustomIconUUID,
		Icon:            stagingIcon(cg.CustomIconUUID, cg.CustomIcon),
		CreatedAt:       cg.Times.Created,
		ModifiedAt:      cg.Times.Modified,
		LocationChanged: cg.Times.LocationChanged,
	}, nil
}

// rewriteLastModificationTime erstatter den første forekomst af
// <LastModificationTime>...</LastModificationTime> i fragmentet med en frisk
// ISO-tidsstempel. Den første forekomst er entry'ens egen Times — historiske
// versioner ligger i <History> bagefter og forbliver uændret.
//
// Bruges kun på legacy-XML-stien i decryptToFragment; canonical-pull-stien
// sætter Modified direkte på Entry.Times før ToInnerXML. Funktionen kan
// fjernes når legacy-blobs er udfaset (E1 i v3-canonical-entry-format.md).
func rewriteLastModificationTime(fragment []byte, t time.Time) []byte {
	loc := lastModificationTimeRe.FindIndex(fragment)
	if loc == nil {
		return fragment
	}
	iso := t.UTC().Format("2006-01-02T15:04:05Z")
	replacement := []byte("<LastModificationTime>" + iso + "</LastModificationTime>")
	out := make([]byte, 0, len(fragment)+len(replacement)-(loc[1]-loc[0]))
	out = append(out, fragment[:loc[0]]...)
	out = append(out, replacement...)
	out = append(out, fragment[loc[1]:]...)
	return out
}

// copyFile er en minimal helper til backup/restore. Ikke atomisk — men vi
// bruger den kun lige før merge, hvor atomicitet ikke er påkrævet.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
