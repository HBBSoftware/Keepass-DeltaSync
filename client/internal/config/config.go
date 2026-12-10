// SPDX-License-Identifier: GPL-3.0-or-later

// Package config læser og skriver klient-konfigurationen i TOML.
// Filen ligger i OS-konventionel config-mappe under "keepass-deltasync/config.toml".
// Eksempel:
//
//	[server]
//	url          = "https://deltasync.example.dk"
//	device_token = "..."
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/BurntSushi/toml"
)

// Base64Bytes er en []byte der serialiseres som base64-string i TOML. Bruges
// til binære felter (device private key) der ellers ikke passer i TOML's
// string-format. Tomme slices serialiseres som tom string og round-trip'er
// tilbage til nil ved Load.
type Base64Bytes []byte

// MarshalText implementerer encoding.TextMarshaler så BurntSushi/toml
// encoder feltet som base64-string.
func (b Base64Bytes) MarshalText() ([]byte, error) {
	if len(b) == 0 {
		return []byte{}, nil
	}
	return []byte(base64.StdEncoding.EncodeToString(b)), nil
}

// UnmarshalText implementerer encoding.TextUnmarshaler så BurntSushi/toml
// decoder en base64-string tilbage til bytes. Tom string giver nil-slice.
func (b *Base64Bytes) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*b = nil
		return nil
	}
	decoded, err := base64.StdEncoding.DecodeString(string(text))
	if err != nil {
		return fmt.Errorf("decode base64: %w", err)
	}
	*b = decoded
	return nil
}

const (
	appDir     = "keepass-deltasync"
	configFile = "config.toml"
	dirPerm    = 0o700
	filePerm   = 0o600
)

// Config repræsenterer hele config-filen.
//
// Language SKAL stå før tabel-felterne (Server/Databases): TOML's encoder
// skriver felter i struct-rækkefølge, og en bar nøgle efter en [tabel] ville
// fejlagtigt blive parset som hørende til den tabel. Tom værdi (eller "en")
// betyder engelsk (default); "da" vælger dansk. Bruges pt. kun af `tui`.
type Config struct {
	Language  string     `toml:"language,omitempty"`
	Server    Server     `toml:"server"`
	Databases []Database `toml:"database"`

	// KnownKeys husker hvilken public-key hver modtager havde sidst vi delte
	// med dem: username → crypto.KeyID (fuld SHA-256, hex). Serveren leverer
	// modtagerens nøgle, så uden denne hukommelse kan en kompromitteret server
	// skifte den ud uden at nogen opdager det. Kendt og uændret nøgle → del
	// uden spørgsmål; ny eller ændret → brugeren skal sammenligne aftrykket.
	// Lokal for denne maskine; den synkroniseres ikke.
	KnownKeys map[string]string `toml:"known_keys,omitempty"`
}

// KnownKey returnerer den gemte KeyID for username, eller "" hvis vi aldrig
// har delt med dem fra denne maskine.
func (c *Config) KnownKey(username string) string {
	return c.KnownKeys[username]
}

// RememberKey gemmer username's nuværende KeyID. Caller'en skal selv Save().
func (c *Config) RememberKey(username, keyID string) {
	if c.KnownKeys == nil {
		c.KnownKeys = map[string]string{}
	}
	c.KnownKeys[username] = keyID
}

// Server holder server-URL og device-token (sat efter enrollment).
//
// DevicePrivateKey er denne enheds X25519 private-key til v2-sharing's
// sealed-box key-wrapping. Genereres lokalt ved enroll, public-delen
// uploades til server, private-delen forbliver kun lokalt. Legacy enheder
// (enrolled før v2) har feltet tomt indtil auto-upgrade kører.
type Server struct {
	URL              string      `toml:"url"`
	DeviceToken      string      `toml:"device_token,omitempty"`
	DevicePrivateKey Base64Bytes `toml:"device_private_key,omitempty"`
}

// Database er bindingen mellem en lokal .kdbx-fil og en database registreret
// hos serveren. RemoteID er den server-genererede UUID — den UUID HKDF bruger
// til at derivere entry-nøgler, så samme masterpassword på forskellige
// databaser ikke giver samme nøglemateriale.
//
// EntryStates er per-entry mtime-tracking: en map fra entry-UUID til den
// senest pushede (eller pullede) mtime som ISO 8601-streng. Push-delta
// sammenligner pr. entry mod denne map, så hverken just-pullede entries
// re-pushes eller same-second-edits mistes. Hvis en entry ikke er i map'en
// betragtes den som "aldrig pushet" og pushes næste sync.
//
// LastPush er beholdt som deprecated felt for bagudkompatibilitet med ældre
// configs — feltet skrives ikke længere af klienten, men eksisterende værdier
// bevares så manuel inspektion stadig giver mening.
type Database struct {
	Name        string            `toml:"name"`
	LocalPath   string            `toml:"local_path"`
	RemoteID    string            `toml:"remote_id"`
	LastSeq     int64             `toml:"last_seq"`
	LastPush    string            `toml:"last_push,omitempty"`
	EntryStates map[string]string `toml:"entry_states,omitempty"`

	// KnownGroups er sættet af gruppe-UUID'er vi senest har synket (v4
	// group-sync). Push differ det mod de aktuelle grupper i kdbx-eksporten:
	// en gruppe der var kendt men ikke længere findes lokalt (slettet eller
	// flyttet til papirkurv) tombstones på serveren. Uden dette ville slettede
	// grupper efterlade tomme gruppe-shells på andre enheder.
	KnownGroups []string `toml:"known_groups,omitempty"`

	// LocalID sættes KUN af `add-local`, som registrerer en .kdbx der aldrig
	// skal synkroniseres — den findes så browser-hosten (og dermed
	// Firefox-udvidelsen) kan søge i den uden at der er en server involveret.
	// Den er lokalt genereret og forlader aldrig maskinen.
	//
	// Grunden til at den findes overhovedet: keyringen er nøglet på RemoteID
	// (se keyring.Set/Get), og en database uden server har ikke sådan én. Uden
	// et lokalt id ville alle lokal-kun databaser dele samme keyring-slot.
	LocalID string `toml:"local_id,omitempty"`

	// Role og KeyCheck er hvad denne enhed ved om databasens nøgle, uafhængigt
	// af serveren. Serveren fortæller ved hver kørsel om vi er "owner" eller
	// "member", og det afgør om nøglen afledes af masterpassword'et eller
	// pakkes ud af en wrapped_master_key som serveren leverer. Uden en lokal
	// hukommelse kunne en kompromitteret server kalde en ejer for medlem, give
	// sin egen nøgle med, og få alt nyt krypteret under den.
	//
	// Role sættes ved init/init-shared (ældre bindinger: første kørsel efter
	// opdateringen) og må aldrig skifte. KeyCheck er crypto.KeyCheck(entryKey)
	// og gemmes kun når nøglen bevisligt er rigtig: ved init, init-shared, og
	// når en blob fra serveren lader sig dekryptere.
	Role     string `toml:"role,omitempty"`
	KeyCheck string `toml:"key_check,omitempty"`

	// IconsSynced er sat når denne enhed én gang har gensendt alle entries og
	// grupper med et custom ikon, nu med billedet. Klienter før 1.10.4 sendte
	// kun referencen (#5), så de entries der allerede lå på serveren, havde
	// intet billede at give videre. Gensendelsen sker ved første push efter
	// opdateringen og aldrig igen.
	IconsSynced bool `toml:"icons_synced,omitempty"`

	// PullSchema er den version af wire-formatet denne enhed senest har
	// hentet HELE databasen med. Når en klient lærer et nyt felt (som
	// ikonbilleder i 1.10.4), har entries den allerede har pullet med en
	// ældre klient, felterne smidt væk, og last_seq er rykket forbi dem —
	// de hentes aldrig igen (#7). Er værdien lavere end klientens, henter
	// næste pull alt fra seq 0 én gang og sætter den.
	PullSchema int `toml:"pull_schema,omitempty"`

	// Tombstones er de UUID'er serveren har en sletning for, som denne enhed
	// har hentet (#8, docs/desktop-tombstones.md). `keepassxc-cli merge`
	// udfører ikke sletninger, så klienten gør det selv, og listen husker
	// hvor langt den er nået:
	//
	//   - Pending: sletningen er ikke udført lokalt endnu (tvetydig sti,
	//     gruppe med indhold uden sletning, fejl). Prøves igen.
	//   - Ellers: udført. Push sender aldrig en sletning for et UUID på
	//     listen, så objektet i papirkurven ikke sendes i ring mellem enhederne.
	//
	// Et UUID fjernes, når objektet er ændret lokalt efter sletningen (lokal
	// ændring vinder og pushes), eller når serveren sender en levende version
	// (restore).
	Tombstones map[string]Tombstone `toml:"tombstones,omitempty"`
}

// Tombstone er én sletning fra serveren; se Database.Tombstones.
type Tombstone struct {
	DeletedAt string `toml:"deleted_at"` // RFC 3339, serverens modified_at
	Pending   bool   `toml:"pending,omitempty"`
	// Keep: objektet bliver stående, fordi det er ændret her efter
	// sletningen eller rummer noget nyt. Næste push sender det med
	// LocationChanged = nu, så enheder der har det i papirkurven, flytter
	// det ud igen; derefter glemmes sletningen.
	Keep bool `toml:"keep,omitempty"`
}

// DeletedAtTime er DeletedAt som tid; zero-time hvis feltet er korrupt.
func (t Tombstone) DeletedAtTime() time.Time {
	v, err := time.Parse(time.RFC3339, t.DeletedAt)
	if err != nil {
		return time.Time{}
	}
	return v
}

// AddTombstone registrerer en hentet sletning. En sletning vi allerede har
// udført med samme eller nyere tidspunkt, røres ikke — ellers ville hvert
// fuldt pull sætte alle gamle sletninger i kø igen. En nyere sletning
// sættes i kø.
func (d *Database) AddTombstone(uuid string, deletedAt time.Time) {
	if d.Tombstones == nil {
		d.Tombstones = make(map[string]Tombstone)
	}
	if prev, ok := d.Tombstones[uuid]; ok && !prev.Pending && !deletedAt.After(prev.DeletedAtTime()) {
		return
	}
	d.Tombstones[uuid] = Tombstone{DeletedAt: deletedAt.UTC().Format(time.RFC3339), Pending: true}
}

// PendingTombstones tæller de sletninger, der endnu ikke er udført lokalt.
func (d *Database) PendingTombstones() int {
	n := 0
	for _, t := range d.Tombstones {
		if t.Pending {
			n++
		}
	}
	return n
}

// LocalOnly rapporterer om databasen kun er registreret lokalt — altså at der
// ikke er nogen server-side database at synkronisere med. Alt der taler med
// serveren skal afvise sådan en frem for at sende en tom UUID afsted.
func (d *Database) LocalOnly() bool { return d.RemoteID == "" }

// SecretID er den nøgle databasens masterpassword ligger under i OS-keyringen.
// For en synkroniseret database er det server-UUID'en; for en lokal-kun
// database det lokalt genererede id.
func (d *Database) SecretID() string {
	if d.RemoteID != "" {
		return d.RemoteID
	}
	return d.LocalID
}

// RecordEntryState gemmer den seneste sete mtime for en entry (eller deletion).
// Initialiserer map'en lazy. Bruges efter både push og pull.
func (d *Database) RecordEntryState(uuid, mtimeISO string) {
	if d.EntryStates == nil {
		d.EntryStates = make(map[string]string)
	}
	d.EntryStates[uuid] = mtimeISO
}

// RecordEntryStateIfNewer gemmer mtimeISO, men kun hvis den er SENERE end den
// allerede registrerede værdi. Bruges på pull-siden.
//
// Staten betyder "den seneste version vi har set af dette objekt", og den må
// aldrig rulle baglæns. Push registrerer laterTime(ModifiedAt, LocationChanged)
// for at fange flytninger, mens serveren kun kender ModifiedAt. Uden denne
// vagt ville et pull af vores eget push sætte staten tilbage til ModifiedAt,
// hvorefter push-tjekket ville sige ja igen — og entry'en re-pushes for evigt.
func (d *Database) RecordEntryStateIfNewer(uuid, mtimeISO string) {
	if d.EntryStates == nil {
		d.EntryStates = make(map[string]string)
	}
	if prev, ok := d.EntryStates[uuid]; ok {
		prevT, perr := time.Parse(time.RFC3339, prev)
		newT, nerr := time.Parse(time.RFC3339, mtimeISO)
		// Korrupt gemt værdi: lad den nye overskrive, så vi recovers.
		if perr == nil && nerr == nil && !newT.After(prevT) {
			return
		}
	}
	d.EntryStates[uuid] = mtimeISO
}

// FindDatabase returnerer en pointer til den lokale database med det navn,
// eller nil hvis ingen findes. Pointeren tillader caller'en at mutere
// LastSeq/LastPush efter en sync.
func (c *Config) FindDatabase(name string) *Database {
	for i := range c.Databases {
		if c.Databases[i].Name == name {
			return &c.Databases[i]
		}
	}
	return nil
}

// AddDatabase tilføjer en ny database-binding. Caller skal selv sørge for at
// navnet ikke kollidere — FindDatabase før dette kald.
func (c *Config) AddDatabase(db Database) {
	c.Databases = append(c.Databases, db)
}

// Path returnerer den fulde sti til config-filen. Mappen oprettes ikke her.
//
// $KEEPASS_DELTASYNC_CONFIG overrider hele stien — bruges til at køre flere
// brugeres klienter parallelt på samme maskine (test- og delings-scenarier).
// Værdien skal være den fulde sti til config.toml-filen, ikke kun mappen.
func Path() (string, error) {
	if override := os.Getenv("KEEPASS_DELTASYNC_CONFIG"); override != "" {
		return override, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config dir: %w", err)
	}
	return filepath.Join(base, appDir, configFile), nil
}

// Load læser config-filen. Hvis filen ikke findes returneres en tom Config
// uden fejl, så førstegangsbrugere kan køre `enroll` uden manuelt setup.
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}

	var cfg Config
	_, err = toml.DecodeFile(path, &cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return &cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return &cfg, nil
}

// Save skriver config atomisk: write til temp + rename. Mappen oprettes om
// nødvendigt med restriktive permissions (token er hemmelig).
func Save(cfg *Config) error {
	path, err := Path()
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, configFile+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op hvis renamed

	if err := os.Chmod(tmpPath, filePerm); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp: %w", err)
	}

	enc := toml.NewEncoder(tmp)
	if err := enc.Encode(cfg); err != nil {
		tmp.Close()
		return fmt.Errorf("encode toml: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}
