// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.sync

import app.keemobile.kotpass.cryptography.EncryptedValue
import app.keemobile.kotpass.database.Credentials
import app.keemobile.kotpass.database.KeePassDatabase
import app.keemobile.kotpass.database.encode
import app.keemobile.kotpass.database.findEntries
import app.keemobile.kotpass.database.modifiers.modifyParentGroup
import app.keemobile.kotpass.errors.CryptoError
import app.keemobile.kotpass.models.EntryFields
import app.keemobile.kotpass.models.EntryValue
import app.keemobile.kotpass.models.Meta
import app.keemobile.kotpass.models.TimeData
import org.junit.jupiter.api.Test
import java.io.ByteArrayOutputStream
import java.time.Instant
import java.util.UUID
import kotlin.random.Random
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import app.keemobile.kotpass.models.Entry as KotpassEntry

/**
 * #9: en fil overskrevet med en kortere version uden at blive afkortet.
 * KeePassXC åbner den; kotpass meldte "forkert password" for KDBX 3.x.
 */
class KdbxDecoderTest {
    private val credentials = Credentials.from(EncryptedValue.fromString("rigtigt"))

    private fun entry(r: Random, i: Int): KotpassEntry {
        val now = Instant.parse("2026-05-29T10:00:00Z")
        fun s(n: Int) = (1..n).map { "abcæøå€😀xyz0123 ".random(r) }.joinToString("")
        return KotpassEntry(
            uuid = UUID(r.nextLong(), r.nextLong()),
            fields = EntryFields(mapOf(
                "Title" to EntryValue.Plain("t$i"),
                "Password" to EntryValue.Encrypted(EncryptedValue.fromString(s(r.nextInt(0, 40)))),
                "Notes" to EntryValue.Plain(s(r.nextInt(0, 400))),
            )),
            times = TimeData(now, now, now, null, now, false, 0),
        )
    }

    private fun encode(v4: Boolean, n: Int, seed: Int = 1): ByteArray {
        val r = Random(seed)
        val db = (if (v4) KeePassDatabase.Ver4x.create("Root", Meta(generator = "test"), credentials)
            else KeePassDatabase.Ver3x.create("Root", Meta(generator = "test"), credentials))
            .modifyParentGroup { copy(entries = entries + (0 until n).map { entry(r, it) }) }
        return ByteArrayOutputStream().also { db.encode(it) }.toByteArray()
    }

    /** Den lille fil skrevet oven i den store uden afkortning. */
    private fun overwritten(v4: Boolean): Pair<ByteArray, Int> {
        val big = encode(v4, 200)
        val small = encode(v4, 150)
        return small + big.copyOfRange(small.size, big.size) to big.size - small.size
    }

    private fun count(db: KeePassDatabase) = db.findEntries { true }.sumOf { it.second.size }

    @Test
    fun `kdbx3 with old bytes after the end is read`() {
        val (bytes, tail) = overwritten(v4 = false)
        val d = KdbxDecoder.decode(bytes, credentials)
        assertEquals(150, count(d.db))
        assertEquals(tail, d.trimmedTrailingBytes)
    }

    @Test
    fun `kdbx3 with old bytes and the wrong password is still a wrong password`() {
        val (bytes, _) = overwritten(v4 = false)
        assertFailsWith<CryptoError.InvalidKey> {
            KdbxDecoder.decode(bytes, Credentials.from(EncryptedValue.fromString("forkert")))
        }
    }

    @Test
    fun `clean kdbx3 trims nothing, wrong password fails`() {
        val bytes = encode(v4 = false, 30)
        assertEquals(0, KdbxDecoder.decode(bytes, credentials).trimmedTrailingBytes)
        assertFailsWith<CryptoError.InvalidKey> {
            KdbxDecoder.decode(bytes, Credentials.from(EncryptedValue.fromString("forkert")))
        }
    }

    @Test
    fun `kdbx3 at many sizes with old bytes after the end`() {
        // Padding-længden afhænger af indholdets længde; ram alle 16 værdier.
        val pads = mutableSetOf<Int>()
        for (seed in 0 until 40) {
            val small = encode(false, 5 + seed % 7, seed)
            val tail = ByteArray(16 * (1 + seed % 5)) { (it * 31 + seed).toByte() }
            val d = KdbxDecoder.decode(small + tail, credentials)
            assertEquals(tail.size, d.trimmedTrailingBytes, "seed $seed")
            pads += small.size % 16
        }
    }

    @Test
    fun `kdbx4 with old bytes after the end was never affected`() {
        val (bytes, _) = overwritten(v4 = true)
        val d = KdbxDecoder.decode(bytes, credentials)
        assertEquals(150, count(d.db))
        assertEquals(0, d.trimmedTrailingBytes)
    }
}
