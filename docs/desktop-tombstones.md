# Sletninger på desktop (issue #8)

Status: **BESLUTTET** 2026-12-10, udgivet i client 1.10.6. Gælder
desktop-klienten (Go). Android: se "Opfølgning" nederst.

## Problemet

Indtil nu lagde pull hver hentet tombstone i `<DeletedObjects>` i
staging-databasen og stolede på, at `keepassxc-cli merge -s` slettede det
matchende objekt. Det gør den ikke. KeePassXC's `Merger::mergeDeletions`
udfører kun sletninger i tilstanden `Synchronize`, og `keepassxc-cli merge`
bruger altid `KeepNewer`. Tilstanden ligger ikke i kdbx-filen, og CLI'en har
ingen parameter til den. Sletninger er derfor aldrig nået ud til andre
desktop-enheder, selv om loggen skrev "+ N tombstones". Bekræftet med
keepassxc-cli 2.8.0.

Under rettelsen dukkede en fejl mere op, på afsendersiden: når man sletter en
mappe, flytter KeePassXC kun selve mappen til papirkurven, og entries i den
beholder deres gamle `LocationChanged`. Push brugte det som slettetidspunkt,
fandt det ældre end entry'ens sidste sync og sendte aldrig sletningen. Kun
mappens sletning nåede serveren, og en ny enhed fik mappens entries lagt i
roden. Rettet i `collectTree` (`client/internal/kdbx/xml.go`): entries i en
slettet mappe får mappens flyttetidspunkt.

## Løsningen

Klienten udfører selv sletningerne med `keepassxc-cli rm` (entries) og
`rmdir` (grupper):

1. Slå UUID'et op i den lokale eksport og byg den fulde sti
   (`/Gruppe/Under/Titel`, grupper med `/` til sidst).
2. Kør `rm`/`rmdir`. Det flytter objektet til papirkurven, præcis som
   brugeren gjorde på den enhed, sletningen kom fra. Er papirkurven slået
   fra, sletter KeePassXC objektet helt. Ligger objektet allerede i
   papirkurven, køres intet: `rm` i papirkurven sletter for good.
3. Eksportér igen og kontrollér **på UUID**, at det planlagte er i
   papirkurven, og at intet andet er forsvundet. Er noget andet forsvundet,
   lægges backuppen tilbage, og ingen sletninger regnes for udført.

Klientens tilstandsfil får en liste over UUID'er, der er slettet på serveren
(`tombstones`: UUID → sletningstidspunkt, `pending`, `keep`). Både hentede
sletninger og enhedens egne står på listen. Den bruges til:

- **Ingen ring.** Et objekt i papirkurven ligner ellers en ny sletning med et
  nyere tidspunkt, og så ville enhederne sende den frem og tilbage. Push
  sender aldrig en sletning for et UUID på listen.
- **Intet går tabt.** En sletning der ikke kunne udføres, står som `pending`
  og prøves igen. Før var den tabt, fordi seq var rykket forbi den.
- **Genopstandelse fanges.** Dukker et slettet objekt op igen uden at være
  ændret efter sletningen, sættes sletningen i kø igen og udføres i samme
  push. Det sker, når KeePassXC gemmer en gammel udgave oven i, og når en
  merge flytter en hel mappe ud af papirkurven med slettet indhold i.
- **Gendannelse virker.** Hentes objektet tilbage fra papirkurven, er dets
  `LocationChanged` nyere end sletningen; det pushes som normalt, og
  sletningen glemmes. Det samme sker, når serveren sender en levende
  version (restore).

Opsummeringen tæller udførte sletninger, ikke modtagne, og nævner dem der
venter.

`pull_schema` er hævet til 2, så hver desktop-enhed henter alt fra seq 0 én
gang og udfører de sletninger, der aldrig blev udført.

### Lokal ændring vinder

En sletning udføres kun, hvis den er nyere end den lokale ændring af objektet
(`LastModificationTime` eller `LocationChanged`, det seneste). Er objektet
ændret lokalt bagefter, beholdes det (`keep`) og sendes igen med
`LocationChanged` = nu. Det nye tidspunkt er nødvendigt: enheder der har
objektet i papirkurven, flytter det kun ud igen ved merge, når
`LocationChanged` er nyere end deres egen.

### Grupper: indholdet bestemmer

En slettet gruppe tager sit indhold med i papirkurven, ligesom på den enhed
der slettede den. Kun **nyt** indhold holder gruppen i live:

- noget der er ændret eller flyttet ind efter gruppens sletning, eller
- noget serveren aldrig har set fra denne enhed (oprettet her, ikke sendt).

Så beholdes gruppen med det nye indhold og sendes igen; indhold med sin egen
sletning slettes stadig enkeltvis. Indholdets egne sletninger kan ikke være
kravet: ældre klienter og Android sender kun gruppens.

## Beslutning: tvetydige stier slettes ikke

`keepassxc-cli rm` og `rmdir` tager kun en **sti**, ikke et UUID. Vi ved altid
præcis, hvilket UUID der skal væk, men kan kun sige det til KeePassXC som
`/Mail/Gmail`. Afprøvet med 2.8.0:

- Med `/` foran matcher den hele stien. Uden matcher den også en bar titel
  hvor som helst i træet (`rm X` fandt `G/X`). Klienten bruger altid `/`.
- Har to entries samme sti, tager den den første, den møder.
- Stien `/` alene matcher en entry uden titel i roden.
- En titel med `/` kan give samme sti som en entry i en undergruppe
  (`/a/b`).

Derfor: **hvis et andet objekt af samme slags har samme fulde sti, eller
navnet er tomt, sletter klienten ikke.** Den advarer med sti og UUID, og
sletningen står tilbage som `pending`. Omdøber brugeren den ene, udføres den
ved næste sync. En titel med `/` er i orden, så længe stien er entydig.

Hellere en indgang for meget end at slette den forkerte. Det er sjældent at
have to ens titler i samme gruppe, men det sker (flere konti hos samme
tjeneste).

### Fravalgt

- **Lade klienten selv skrive kdbx-filen**, som Android gør. Det fjerner
  tvetydigheden helt, men er en langt større ændring: klienten rører i dag kun
  filen gennem keepassxc-cli, og alle formater, nøglefiler og KDF'er skulle
  understøttes. Kan genovervejes, hvis tvetydige stier viser sig at være et
  reelt problem.
- **Endelig sletning** (`rm` to gange). Papirkurven er mildere, svarer til
  brugerens egen handling og halverer antallet af kald. Den er også det, der
  gør KeePassXC's egen merge harmløs, hvis databasen er åben med ændringer
  der ikke er gemt: en flytning fletter KeePassXC korrekt, en sletning ikke.
- **Vente på indholdets sletninger**, før en gruppe slettes. Var første
  udkast, men afsenderen sender dem ikke altid, så gruppen ville vente for
  evigt.
- **Eksport → XML → import** af hele databasen. Import laver en ny database
  og mister nøglefil og KDF-indstillinger.

## Restrisici

- **Ure.** "Lokal ændring vinder" sammenligner enhedernes ure, som resten af
  systemet. Går et ur flere minutter forkert, og redigerer man næsten
  samtidig, kan det forkerte valg træffes. Serveren gemmer de sidste 3
  versioner.
- **Samtidig skrivning.** Gemmer KeePassXC i præcis samme øjeblik som `rm`
  skriver filen, kan den ene skrivning gå tabt. Samme risiko som merge.
- **Samme sekund.** KDBX gemmer tider i hele sekunder. Slettes et objekt i
  samme sekund, som det sidst blev synket, ligner sletningen noget der
  allerede er sendt. Gammel begrænsning, som et menneske ikke rammer.
- **Ikke-opdaterede enheder** udfører stadig ikke sletninger.

## Opfølgning: Android

Android modtager sletninger korrekt, men har afsenderfejlen: entries i en
slettet mappe får deres egen `LocationChanged` som slettetidspunkt
(`KotpassLocalStateAdapter.read`), så deres sletninger sendes ikke. Testen
`read tombstones entries in a deleted folder inside the recycle bin` sætter
`locationChanged` på entries, hvilket KeePass ikke gør. Bør rettes som på
desktop. Desktop-modtagere klarer det allerede (gruppen tager indholdet med).
