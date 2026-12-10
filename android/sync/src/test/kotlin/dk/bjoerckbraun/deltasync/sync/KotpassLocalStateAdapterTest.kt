// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.sync

import app.keemobile.kotpass.constants.GroupOverride
import app.keemobile.kotpass.cryptography.EncryptedValue
import app.keemobile.kotpass.database.Credentials
import app.keemobile.kotpass.database.KeePassDatabase
import app.keemobile.kotpass.database.decode
import app.keemobile.kotpass.database.encode
import app.keemobile.kotpass.database.findEntries
import app.keemobile.kotpass.database.modifiers.modifyContent
import app.keemobile.kotpass.database.modifiers.modifyMeta
import app.keemobile.kotpass.database.modifiers.modifyParentGroup
import app.keemobile.kotpass.models.DeletedObject
import app.keemobile.kotpass.models.EntryFields
import app.keemobile.kotpass.models.EntryValue
import app.keemobile.kotpass.models.Group
import app.keemobile.kotpass.models.Meta
import app.keemobile.kotpass.models.TimeData
import kotlinx.datetime.Instant
import kotlinx.datetime.toJavaInstant
import org.junit.jupiter.api.Test
import java.util.UUID
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertTrue
import app.keemobile.kotpass.models.Entry as KotpassEntry

class KotpassLocalStateAdapterTest {

    private val credentials = Credentials.from(EncryptedValue.fromString("test-password"))

    @Test
    fun `read empty database yields empty state`() {
        val db = freshDatabase()
        val state = KotpassLocalStateAdapter.read(db)
        assertTrue(state.entries.isEmpty())
        assertEquals(0L, state.lastSeq)
    }

    @Test
    fun `read database with entries maps to LocalState`() {
        val uuid1 = UUID.fromString("11111111-1111-1111-1111-111111111111")
        val uuid2 = UUID.fromString("22222222-2222-2222-2222-222222222222")

        val db = freshDatabase().modifyParentGroup {
            copy(entries = entries + listOf(
                kotpassEntry(uuid1, "First"),
                kotpassEntry(uuid2, "Second"),
            ))
        }

        val state = KotpassLocalStateAdapter.read(db)

        assertEquals(2, state.entries.size)
        val first = state.entries[uuid1.toString()]
        assertNotNull(first)
        assertEquals("First", first.strings["Title"]?.v)
        val second = state.entries[uuid2.toString()]
        assertNotNull(second)
        assertEquals("Second", second.strings["Title"]?.v)
    }

    @Test
    fun `applyToDatabase adds new entry to root group`() {
        val originalDb = freshDatabase()
        val state = LocalState(
            entries = mutableMapOf(
                "33333333-3333-3333-3333-333333333333" to dk.bjoerckbraun.deltasync.canonical.Entry(
                    v = dk.bjoerckbraun.deltasync.canonical.SchemaVersion,
                    uuid = "33333333-3333-3333-3333-333333333333",
                    times = dk.bjoerckbraun.deltasync.canonical.Times(
                        created = Instant.parse("2026-05-01T10:00:00Z"),
                        modified = Instant.parse("2026-05-29T10:00:00Z"),
                        accessed = Instant.parse("2026-05-29T10:00:00Z"),
                        locationChanged = Instant.parse("2026-05-01T10:00:00Z"),
                    ),
                    strings = mapOf(
                        "Title" to dk.bjoerckbraun.deltasync.canonical.EntryString(v = "Added"),
                    ),
                ),
            ),
        )

        val newDb = KotpassLocalStateAdapter.applyToDatabase(state, originalDb)

        val entries = newDb.findEntries { true }.flatMap { (_, list) -> list }
        assertEquals(1, entries.size)
        assertEquals("Added", entries.first().fields["Title"]?.content)
    }

    @Test
    fun `applyToDatabase updates existing entry`() {
        val uuid = UUID.fromString("44444444-4444-4444-4444-444444444444")
        val originalDb = freshDatabase().modifyParentGroup {
            copy(entries = entries + kotpassEntry(uuid, "Original"))
        }

        val state = KotpassLocalStateAdapter.read(originalDb)
        // Modificer entry'en
        val modified = state.entries[uuid.toString()]!!
            .copy(strings = mapOf(
                "Title" to dk.bjoerckbraun.deltasync.canonical.EntryString(v = "Modified"),
            ))
        state.entries[uuid.toString()] = modified

        val newDb = KotpassLocalStateAdapter.applyToDatabase(state, originalDb)

        val entries = newDb.findEntries { true }.flatMap { (_, list) -> list }
        assertEquals(1, entries.size)
        assertEquals("Modified", entries.first().fields["Title"]?.content)
    }

    @Test
    fun `applyToDatabase removes tombstoned entries`() {
        val uuid = UUID.fromString("55555555-5555-5555-5555-555555555555")
        val originalDb = freshDatabase().modifyParentGroup {
            copy(entries = entries + kotpassEntry(uuid, "ToDelete"))
        }

        val state = LocalState(
            tombstones = mutableMapOf(
                uuid.toString() to Instant.parse("2026-05-29T10:00:00Z"),
            ),
        )

        val newDb = KotpassLocalStateAdapter.applyToDatabase(state, originalDb)

        val entries = newDb.findEntries { true }.flatMap { (_, list) -> list }
        assertEquals(0, entries.size)
    }

    @Test
    fun `read after applyToDatabase round-trips entry data`() {
        val uuid = UUID.fromString("66666666-6666-6666-6666-666666666666")
        val originalDb = freshDatabase().modifyParentGroup {
            copy(entries = entries + kotpassEntry(uuid, "RoundTripTitle"))
        }

        val state1 = KotpassLocalStateAdapter.read(originalDb)
        val sameDb = KotpassLocalStateAdapter.applyToDatabase(state1, originalDb)
        val state2 = KotpassLocalStateAdapter.read(sameDb)

        assertEquals(1, state2.entries.size)
        assertEquals(
            "RoundTripTitle",
            state2.entries[uuid.toString()]?.strings?.get("Title")?.v,
        )
    }

    @Test
    fun `read materializes DeletedObjects as tombstones`() {
        val liveUuid = UUID.fromString("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
        val deletedUuid = UUID.fromString("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
        val deletionTime = Instant.parse("2026-05-30T12:00:00Z")

        val db = freshDatabase()
            .modifyParentGroup { copy(entries = entries + kotpassEntry(liveUuid, "Live")) }
            .modifyContent {
                copy(deletedObjects = deletedObjects + DeletedObject(
                    id = deletedUuid,
                    deletionTime = deletionTime.toJavaInstant(),
                ))
            }

        val state = KotpassLocalStateAdapter.read(db)

        assertEquals(1, state.entries.size)
        assertTrue(state.entries.containsKey(liveUuid.toString()))
        assertEquals(1, state.tombstones.size)
        assertEquals(deletionTime, state.tombstones[deletedUuid.toString()])
    }

    @Test
    fun `read synthesizes recycle-bin entries as tombstones`() {
        val liveUuid = UUID.fromString("cccccccc-cccc-cccc-cccc-cccccccccccc")
        val trashedUuid = UUID.fromString("dddddddd-dddd-dddd-dddd-dddddddddddd")
        val recycleBinId = UUID.fromString("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
        val movedAt = Instant.parse("2026-05-31T08:00:00Z")

        val trashed = kotpassEntry(trashedUuid, "Trashed").let {
            it.copy(times = it.times!!.copy(locationChanged = movedAt.toJavaInstant()))
        }
        val db = freshDatabase()
            .modifyParentGroup {
                copy(
                    entries = entries + kotpassEntry(liveUuid, "Live"),
                    groups = groups + Group(
                        uuid = recycleBinId,
                        name = "Recycle Bin",
                        entries = listOf(trashed),
                    ),
                )
            }
            .modifyMeta { copy(recycleBinEnabled = true, recycleBinUuid = recycleBinId) }

        val state = KotpassLocalStateAdapter.read(db)

        // Den levende entry forbliver aktiv; papirkurv-entry'en bliver et tombstone.
        assertEquals(1, state.entries.size)
        assertTrue(state.entries.containsKey(liveUuid.toString()))
        assertFalse(state.entries.containsKey(trashedUuid.toString()))
        assertEquals(movedAt, state.tombstones[trashedUuid.toString()])
    }

    @Test
    fun `read keeps recycle-bin entries active when recycle bin disabled`() {
        val trashedUuid = UUID.fromString("dddddddd-dddd-dddd-dddd-dddddddddddd")
        val recycleBinId = UUID.fromString("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")

        // Recycle bin udpeget men IKKE aktiveret → entries skal forblive aktive.
        val db = freshDatabase()
            .modifyParentGroup {
                copy(groups = groups + Group(
                    uuid = recycleBinId,
                    name = "Recycle Bin",
                    entries = listOf(kotpassEntry(trashedUuid, "NotReallyTrashed")),
                ))
            }
            .modifyMeta { copy(recycleBinEnabled = false, recycleBinUuid = recycleBinId) }

        val state = KotpassLocalStateAdapter.read(db)

        assertEquals(1, state.entries.size)
        assertTrue(state.entries.containsKey(trashedUuid.toString()))
        assertTrue(state.tombstones.isEmpty())
    }

    @Test
    fun `read lets a live entry win over a stale DeletedObject`() {
        val uuid = UUID.fromString("ffffffff-ffff-ffff-ffff-ffffffffffff")

        val db = freshDatabase()
            .modifyParentGroup { copy(entries = entries + kotpassEntry(uuid, "Resurrected")) }
            .modifyContent {
                copy(deletedObjects = deletedObjects + DeletedObject(
                    id = uuid,
                    deletionTime = Instant.parse("2026-05-01T00:00:00Z").toJavaInstant(),
                ))
            }

        val state = KotpassLocalStateAdapter.read(db)

        assertEquals(1, state.entries.size)
        assertTrue(state.entries.containsKey(uuid.toString()))
        assertTrue(state.tombstones.isEmpty())
    }

    @Test
    fun `read collects groups and sets entry parentGroup`() {
        val rootEntry = UUID.fromString("10000000-0000-0000-0000-000000000001")
        val workId = UUID.fromString("20000000-0000-0000-0000-000000000002")
        val workEntry = UUID.fromString("21000000-0000-0000-0000-000000000021")
        val subId = UUID.fromString("30000000-0000-0000-0000-000000000003")
        val subEntry = UUID.fromString("31000000-0000-0000-0000-000000000031")

        val db = freshDatabase().modifyParentGroup {
            copy(
                entries = entries + kotpassEntry(rootEntry, "RootE"),
                groups = groups + Group(
                    uuid = workId,
                    name = "Work",
                    entries = listOf(kotpassEntry(workEntry, "WorkE")),
                    groups = listOf(
                        Group(
                            uuid = subId,
                            name = "Sub",
                            entries = listOf(kotpassEntry(subEntry, "SubE")),
                        ),
                    ),
                ),
            )
        }

        val state = KotpassLocalStateAdapter.read(db)

        // 3 entries med korrekt parentGroup (Root = sentinel "").
        assertEquals(3, state.entries.size)
        assertEquals("", state.entries[rootEntry.toString()]?.parentGroup)
        assertEquals(workId.toString(), state.entries[workEntry.toString()]?.parentGroup)
        assertEquals(subId.toString(), state.entries[subEntry.toString()]?.parentGroup)

        // 2 grupper (Root emittes ikke); parent-hierarki bevaret.
        assertEquals(2, state.groups.size)
        assertEquals("Work", state.groups[workId.toString()]?.name)
        assertEquals("", state.groups[workId.toString()]?.parentGroup)
        assertEquals(workId.toString(), state.groups[subId.toString()]?.parentGroup)
    }

    @Test
    fun `applyToDatabase builds group tree and places entries`() {
        val workId = "20000000-0000-0000-0000-000000000002"
        val subId = "30000000-0000-0000-0000-000000000003"
        val rootE = "10000000-0000-0000-0000-000000000001"
        val workE = "21000000-0000-0000-0000-000000000021"
        val subE = "31000000-0000-0000-0000-000000000031"

        val state = LocalState(
            groups = mutableMapOf(
                workId to canonicalGroup(workId, parent = "", name = "Work"),
                subId to canonicalGroup(subId, parent = workId, name = "Sub"),
            ),
            entries = mutableMapOf(
                rootE to canonicalEntryP(rootE, parent = "", title = "RootE"),
                workE to canonicalEntryP(workE, parent = workId, title = "WorkE"),
                subE to canonicalEntryP(subE, parent = subId, title = "SubE"),
            ),
        )

        val db = KotpassLocalStateAdapter.applyToDatabase(state, freshDatabase())

        // Læs tilbage og verificér genopbygget hierarki + placering.
        val s2 = KotpassLocalStateAdapter.read(db)
        assertEquals(3, s2.entries.size)
        assertEquals(2, s2.groups.size)
        assertEquals("", s2.entries[rootE]?.parentGroup)
        assertEquals(workId, s2.entries[workE]?.parentGroup)
        assertEquals(subId, s2.entries[subE]?.parentGroup)
        assertEquals("", s2.groups[workId]?.parentGroup)
        assertEquals(workId, s2.groups[subId]?.parentGroup)
    }

    @Test
    fun `applyToDatabase moves entry to another group`() {
        val workId = UUID.fromString("20000000-0000-0000-0000-000000000002")
        val otherId = UUID.fromString("40000000-0000-0000-0000-000000000004")
        val entryId = UUID.fromString("21000000-0000-0000-0000-000000000021")

        val db0 = freshDatabase().modifyParentGroup {
            copy(groups = groups + listOf(
                Group(uuid = workId, name = "Work", entries = listOf(kotpassEntry(entryId, "E"))),
                Group(uuid = otherId, name = "Other"),
            ))
        }

        val state = KotpassLocalStateAdapter.read(db0)
        // Start: entry i Work.
        assertEquals(workId.toString(), state.entries[entryId.toString()]?.parentGroup)
        // Flyt entry til Other i state (som en pull fra en anden enhed ville gøre).
        state.entries[entryId.toString()] = state.entries[entryId.toString()]!!
            .copy(parentGroup = otherId.toString())

        val db = KotpassLocalStateAdapter.applyToDatabase(state, db0)

        val s2 = KotpassLocalStateAdapter.read(db)
        assertEquals(otherId.toString(), s2.entries[entryId.toString()]?.parentGroup)
        // Og entry'en findes kun ét sted.
        assertEquals(1, s2.entries.size)
    }

    @Test
    fun `applyToDatabase resurrects recycle-bin entry without duplicating UUID`() {
        // Regression: en entry der ligger i den lokale papirkurv men er aktiv på
        // serveren (LWW-resurrection). db.findEntries skjuler papirkurven, så den
        // tidligere "findes allerede?"-check så IKKE entry'en og tilføjede en NY
        // kopi ved siden af den i papirkurven → dublet-UUID (KeePassDX flagger det).
        val trashedUuid = UUID.fromString("dddddddd-dddd-dddd-dddd-dddddddddddd")
        val recycleBinId = UUID.fromString("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")

        val db0 = freshDatabase()
            .modifyParentGroup {
                copy(groups = groups + Group(
                    uuid = recycleBinId,
                    name = "Recycle Bin",
                    entries = listOf(kotpassEntry(trashedUuid, "Trashed")),
                ))
            }
            .modifyMeta { copy(recycleBinEnabled = true, recycleBinUuid = recycleBinId) }

        // read() ser entry'en som et tombstone; serveren genopliver den som aktiv.
        val state = KotpassLocalStateAdapter.read(db0)
        assertTrue(state.tombstones.containsKey(trashedUuid.toString()))
        state.tombstones.remove(trashedUuid.toString())
        state.entries[trashedUuid.toString()] = canonicalEntryP(
            trashedUuid.toString(), parent = "", title = "Resurrected",
        )

        val db = KotpassLocalStateAdapter.applyToDatabase(state, db0)

        // Entry'en må kun findes ÉN gang i HELE træet (inkl. papirkurv) — ikke 2.
        assertEquals(1, countOccurrences(db, trashedUuid))
        // Og den ligger nu i Root, ikke i papirkurven.
        assertEquals(1, db.findEntries { true }.flatMap { (_, l) -> l }
            .count { it.uuid == trashedUuid })
    }

    @Test
    fun `applyToDatabase does not duplicate entry in a search-disabled group`() {
        // Regression for det faktiske felt-fund: KeePassDX lægger sine 7
        // skabelon-entries i en gruppe med EnableSearching=false (Meta
        // EntryTemplatesGroup). db.findEntries respekterer GroupOverride og
        // SPRINGER søgnings-deaktiverede grupper over — så den gamle "findes
        // allerede?"-check så aldrig skabelonerne og tilføjede en ny kopi ved
        // hver sync → dublet-UUID (de blev 3x hos brugeren).
        val tmplGroup = UUID.fromString("f6450db6-4ddd-e535-d1c3-7ed445c35aaa")
        val entryId = UUID.fromString("0c4cdb46-5186-e97c-dfb3-78ca0858ec8c")

        val db0 = freshDatabase().modifyParentGroup {
            copy(groups = groups + Group(
                uuid = tmplGroup,
                name = "Skabeloner",
                enableSearching = GroupOverride.Disabled,
                entries = listOf(kotpassEntry(entryId, "Email")),
            ))
        }

        // read() samler entry'en op som aktiv (collectTree springer ikke
        // søgnings-deaktiverede grupper over). En efterfølgende apply af samme
        // state svarer til en pull der leverer entry'en igen.
        val state = KotpassLocalStateAdapter.read(db0)
        assertTrue(state.entries.containsKey(entryId.toString()))

        val db = KotpassLocalStateAdapter.applyToDatabase(state, db0)

        // Må kun findes ÉN gang i HELE træet (findEntries ville ellers maskere
        // dubletten, da den ikke ser den søgnings-deaktiverede gruppe).
        assertEquals(1, countOccurrences(db, entryId))
    }

    @Test
    fun `entries in a deleted folder get the folder's move time`() {
        // Sådan ser det ud i virkeligheden (#8): KeePass flytter kun mappen,
        // så entries i den beholder deres gamle LocationChanged. Var det
        // slettetidspunktet, lå det før entry'ens sidste sync, og sletningen
        // blev aldrig pushet.
        val recycleBinId = UUID.fromString("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
        val folderId = UUID.fromString("aaaa0000-0000-0000-0000-00000000000a")
        val subId = UUID.fromString("bbbb0000-0000-0000-0000-00000000000b")
        val inFolder = UUID.fromString("dddddddd-dddd-dddd-dddd-dddddddddddd")
        val inSub = UUID.fromString("dddddddd-dddd-dddd-dddd-eeeeeeeeeeee")
        val old = Instant.parse("2026-05-01T09:00:00Z").toJavaInstant()
        val movedAt = Instant.parse("2026-05-31T08:00:00Z")
        val oldTimes = TimeData(old, old, old, null, old, false, 0)

        fun oldEntry(uuid: UUID, title: String) = kotpassEntry(uuid, title).let {
            it.copy(times = it.times!!.copy(lastModificationTime = old, locationChanged = old))
        }

        val db = freshDatabase()
            .modifyParentGroup {
                copy(
                    groups = groups + Group(
                        uuid = recycleBinId, name = "Recycle Bin", times = oldTimes,
                        groups = listOf(
                            Group(
                                uuid = folderId, name = "Slettet mappe",
                                times = oldTimes.copy(locationChanged = movedAt.toJavaInstant()),
                                entries = listOf(oldEntry(inFolder, "IFolder")),
                                groups = listOf(
                                    Group(
                                        uuid = subId, name = "Undermappe", times = oldTimes,
                                        entries = listOf(oldEntry(inSub, "ISub")),
                                    ),
                                ),
                            ),
                        ),
                    ),
                )
            }
            .modifyMeta { copy(recycleBinEnabled = true, recycleBinUuid = recycleBinId) }

        val state = KotpassLocalStateAdapter.read(db)

        assertEquals(movedAt, state.tombstones[inFolder.toString()])
        assertEquals(movedAt, state.tombstones[inSub.toString()])
    }

    @Test
    fun `applyToDatabase removes tombstoned group`() {
        val workId = UUID.fromString("20000000-0000-0000-0000-000000000002")
        val db0 = freshDatabase().modifyParentGroup {
            copy(groups = groups + Group(uuid = workId, name = "Work"))
        }
        val state = LocalState(
            tombstones = mutableMapOf(workId.toString() to Instant.parse("2026-06-01T00:00:00Z")),
        )
        val db = KotpassLocalStateAdapter.applyToDatabase(state, db0)
        assertFalse(KotpassLocalStateAdapter.read(db).groups.containsKey(workId.toString()))
    }

    // --- Helpers ---

    /** Tæl forekomster af [uuid] i HELE gruppetræet, inkl. papirkurven (modsat findEntries). */
    @Test
    fun `read tombstones entries in a deleted folder inside the recycle bin`() {
        val liveUuid = UUID.fromString("cccccccc-cccc-cccc-cccc-cccccccccccc")
        val recycleBinId = UUID.fromString("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
        val deletedGroupId = UUID.fromString("aaaa0000-0000-0000-0000-00000000000a")
        val deletedSubGroupId = UUID.fromString("bbbb0000-0000-0000-0000-00000000000b")
        val inFolder = UUID.fromString("dddddddd-dddd-dddd-dddd-dddddddddddd")
        val inSubFolder = UUID.fromString("dddddddd-dddd-dddd-dddd-eeeeeeeeeeee")
        val movedAt = Instant.parse("2026-05-31T08:00:00Z")

        // Mappen blev flyttet til papirkurven på movedAt; uden tider sætter
        // kotpass "nu", og så ville mappen se ud til at være slettet i dag.
        val m = movedAt.toJavaInstant()
        val folderTimes = TimeData(m, m, m, null, m, false, 0)

        fun trashed(uuid: UUID, title: String) = kotpassEntry(uuid, title).let {
            it.copy(times = it.times!!.copy(locationChanged = movedAt.toJavaInstant()))
        }

        // Sådan ser en slettet mappe ud i KeePass: mappen med hele sit indhold
        // ligger som UNDERgruppe af papirkurven — ikke entries direkte i den.
        val db = freshDatabase()
            .modifyParentGroup {
                copy(
                    entries = entries + kotpassEntry(liveUuid, "Live"),
                    groups = groups + Group(
                        uuid = recycleBinId,
                        name = "Recycle Bin",
                        groups = listOf(
                            Group(
                                uuid = deletedGroupId,
                                name = "Slettet mappe",
                                times = folderTimes,
                                entries = listOf(trashed(inFolder, "IFolder")),
                                groups = listOf(
                                    Group(
                                        uuid = deletedSubGroupId,
                                        name = "Undermappe",
                                        times = folderTimes,
                                        entries = listOf(trashed(inSubFolder, "ISubFolder")),
                                    ),
                                ),
                            ),
                        ),
                    ),
                )
            }
            .modifyMeta { copy(recycleBinEnabled = true, recycleBinUuid = recycleBinId) }

        val state = KotpassLocalStateAdapter.read(db)

        // Kun den levende entry overlever; begge entries i den slettede mappe
        // bliver tombstones med flytte-tidspunktet som slettetid.
        assertEquals(1, state.entries.size)
        assertTrue(state.entries.containsKey(liveUuid.toString()))
        assertEquals(movedAt, state.tombstones[inFolder.toString()])
        assertEquals(movedAt, state.tombstones[inSubFolder.toString()])

        // Og ingen af de slettede mapper må rapporteres som levende grupper —
        // så ville de holde sig selv i live på serveren.
        assertTrue(state.groups.isEmpty(), "slettede mapper blev emitteret som levende: ${state.groups.keys}")
    }

    private fun countOccurrences(db: KeePassDatabase, uuid: UUID): Int {
        fun walk(group: Group): Int =
            group.entries.count { it.uuid == uuid } + group.groups.sumOf { walk(it) }
        return walk(db.content.group)
    }

    private fun canonicalGroup(uuid: String, parent: String, name: String) =
        dk.bjoerckbraun.deltasync.canonical.Group(
            v = dk.bjoerckbraun.deltasync.canonical.GroupSchemaVersion,
            uuid = uuid,
            name = name,
            parentGroup = parent,
            times = sampleTimes(),
        )

    private fun canonicalEntryP(uuid: String, parent: String, title: String) =
        dk.bjoerckbraun.deltasync.canonical.Entry(
            v = dk.bjoerckbraun.deltasync.canonical.SchemaVersion,
            uuid = uuid,
            times = sampleTimes(),
            strings = mapOf("Title" to dk.bjoerckbraun.deltasync.canonical.EntryString(v = title)),
            parentGroup = parent,
        )

    private fun sampleTimes() = dk.bjoerckbraun.deltasync.canonical.Times(
        created = Instant.parse("2026-05-01T10:00:00Z"),
        modified = Instant.parse("2026-05-01T10:00:00Z"),
        accessed = Instant.parse("2026-05-01T10:00:00Z"),
        locationChanged = Instant.parse("2026-05-01T10:00:00Z"),
    )

    @Test
    fun `applyToDatabase after a pull leaves untouched timestamps alone`() {
        val folderId = UUID.fromString("f0f0f0f0-f0f0-f0f0-f0f0-f0f0f0f0f0f0")
        val recycleBinId = UUID.fromString("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
        val pulledUuid = UUID.fromString("11111111-1111-1111-1111-111111111111")
        val rootUuid = UUID.fromString("22222222-2222-2222-2222-222222222222")
        val nestedUuid = UUID.fromString("33333333-3333-3333-3333-333333333333")
        val trashedUuid = UUID.fromString("44444444-4444-4444-4444-444444444444")
        val purgedUuid = UUID.fromString("55555555-5555-5555-5555-555555555555")
        val old = Instant.parse("2026-05-29T10:00:00Z").toJavaInstant()
        val oldTimes = TimeData(old, old, old, null, old, false, 0)

        val db = freshDatabase()
            .modifyParentGroup {
                copy(
                    entries = entries + kotpassEntry(pulledUuid, "Pulled") + kotpassEntry(rootUuid, "Root entry"),
                    groups = groups + Group(
                        uuid = folderId, name = "Folder", times = oldTimes,
                        entries = listOf(kotpassEntry(nestedUuid, "Nested")),
                    ) + Group(
                        uuid = recycleBinId, name = "Recycle Bin", times = oldTimes,
                        entries = listOf(kotpassEntry(trashedUuid, "Trashed")),
                    ),
                )
            }
            .modifyMeta { copy(recycleBinEnabled = true, recycleBinUuid = recycleBinId) }
            .modifyContent { copy(deletedObjects = deletedObjects + DeletedObject(purgedUuid, old)) }

        val before = KotpassLocalStateAdapter.read(db)

        // Det SyncEngine.pull gør med én ændring fra serveren.
        val state = KotpassLocalStateAdapter.read(db)
        val serverMtime = Instant.parse("2026-10-17T13:54:00Z")
        state.entries[pulledUuid.toString()] = state.entries.getValue(pulledUuid.toString()).let {
            it.copy(times = it.times.copy(modified = serverMtime))
        }

        // Skriv og genindlæs som en rigtig fil, så alt kotpass gør ved encode tæller med.
        val written = KotpassLocalStateAdapter.applyToDatabase(state, db)
        val bytes = java.io.ByteArrayOutputStream().also { written.encode(it) }.toByteArray()
        val after = KotpassLocalStateAdapter.read(KeePassDatabase.decode(bytes.inputStream(), credentials))

        assertEquals(serverMtime, after.entries.getValue(pulledUuid.toString()).times.modified)
        for (uuid in listOf(rootUuid, nestedUuid)) {
            assertEquals(before.entries.getValue(uuid.toString()).times, after.entries.getValue(uuid.toString()).times, "entry $uuid")
        }
        assertEquals(before.groups.getValue(folderId.toString()).times, after.groups.getValue(folderId.toString()).times, "group")
        assertEquals(before.tombstones, after.tombstones, "tombstones")
    }

    /**
     * #5: billedet bag et custom ikon bor i Meta. read() skal sende det med
     * entry'en, og applyToDatabase() skal lægge det ind på en enhed der kun
     * har referencen — uden at røre entry'ens tid (fejlen med det store push).
     */
    @Test
    fun `custom icon image travels with the entry and is added on apply`() {
        val iconId = UUID.fromString("abababab-abab-abab-abab-abababababab")
        val entryId = UUID.fromString("11111111-1111-1111-1111-111111111111")
        val png = byteArrayOf(0x89.toByte(), 'P'.code.toByte(), 'N'.code.toByte(), 'G'.code.toByte(), 1, 2, 3)
        val old = Instant.parse("2026-05-29T10:00:00Z").toJavaInstant()

        val source = freshDatabase()
            .modifyMeta { copy(customIcons = mapOf(iconId to app.keemobile.kotpass.models.CustomIcon(png, "fav", old))) }
            .modifyParentGroup { copy(entries = entries + kotpassEntry(entryId, "Med ikon").copy(customIconUuid = iconId)) }

        val state = KotpassLocalStateAdapter.read(source)
        val sent = state.entries.getValue(entryId.toString())
        assertNotNull(sent.customIcon)
        assertTrue(sent.customIcon!!.data.contentEquals(png))
        assertEquals("fav", sent.customIcon!!.name)

        // Rundtur gennem JSON, som på wiren.
        val wire = dk.bjoerckbraun.deltasync.canonical.CanonicalJson
        val json = wire.encodeToString(dk.bjoerckbraun.deltasync.canonical.Entry.serializer(), sent)
        val decoded = wire.decodeFromString(dk.bjoerckbraun.deltasync.canonical.Entry.serializer(), json)
        assertEquals(sent, decoded)

        // Modtageren har entry'en med referencen, men ikke billedet.
        val target = freshDatabase()
            .modifyParentGroup { copy(entries = entries + kotpassEntry(entryId, "Med ikon").copy(customIconUuid = iconId)) }
        assertTrue(target.content.meta.customIcons.isEmpty())
        val targetState = KotpassLocalStateAdapter.read(target)
        targetState.entries[entryId.toString()] = decoded

        val result = KotpassLocalStateAdapter.applyToDatabase(targetState, target)
        val icon = result.content.meta.customIcons[iconId]
        assertNotNull(icon, "the missing icon must be added to Meta")
        assertTrue(icon.data.contentEquals(png))
        assertEquals(
            old, result.content.group.entries.single { it.uuid == entryId }.times?.lastModificationTime,
            "adding the icon must not touch the entry's time",
        )
    }

    /** JSON fra en klient uden feltet læses som før. */
    @Test
    fun `entry json without custom_icon still decodes`() {
        val wire = dk.bjoerckbraun.deltasync.canonical.CanonicalJson
        val state = KotpassLocalStateAdapter.read(
            freshDatabase().modifyParentGroup { copy(entries = entries + kotpassEntry(UUID.randomUUID(), "x")) })
        val json = wire.encodeToString(dk.bjoerckbraun.deltasync.canonical.Entry.serializer(), state.entries.values.single())
        assertFalse(json.contains("custom_icon\""), "no icon → no field on the wire: $json")
        wire.decodeFromString(dk.bjoerckbraun.deltasync.canonical.Entry.serializer(), json)
    }

    private fun freshDatabase(): KeePassDatabase =
        KeePassDatabase.Ver4x.create(
            rootName = "Root",
            meta = Meta(generator = "kotpass-test"),
            credentials = credentials,
        )

    private fun kotpassEntry(uuid: UUID, title: String): KotpassEntry {
        val now = Instant.parse("2026-05-29T10:00:00Z").toJavaInstant()
        return KotpassEntry(
            uuid = uuid,
            fields = EntryFields(mapOf("Title" to EntryValue.Plain(title))),
            times = TimeData(
                creationTime = now,
                lastModificationTime = now,
                lastAccessTime = now,
                expiryTime = null,
                locationChanged = now,
                expires = false,
                usageCount = 0,
            ),
        )
    }
}
