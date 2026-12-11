// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.sync

import app.keemobile.kotpass.cryptography.format.KdfProvider
import app.keemobile.kotpass.database.Credentials
import app.keemobile.kotpass.database.KeePassDatabase
import app.keemobile.kotpass.database.decode
import app.keemobile.kotpass.database.header.KdfParameters
import app.keemobile.kotpass.errors.CryptoError
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.security.GeneralSecurityException
import java.security.MessageDigest
import javax.crypto.Cipher
import javax.crypto.spec.IvParameterSpec
import javax.crypto.spec.SecretKeySpec

/**
 * Læser en `.kdbx` og tåler gamle bytes efter databasens slutning (#9).
 *
 * Overskrives en fil med en kortere version uden at blive afkortet, ligger
 * resten af den gamle fil tilbage bagi. Nogle DocumentsProviders ignorerer
 * "t" i "wt". KeePassXC og KeePassDX stopper ved den sidste blok og opdager
 * det aldrig. kotpass dekrypterer KDBX 3.x-indholdet i ét `doFinal`, så
 * resten giver en padding-fejl, som kotpass melder som
 * [CryptoError.InvalidKey], altså "forkert password". KDBX 4 har blokkene
 * uden for krypteringen og er ikke ramt.
 *
 * Fejler en KDBX 3.x-fil med InvalidKey, finder vi selv slutningen: vi
 * dekrypterer uden padding med den nøgle, der allerede er udledt
 * (genbrugt, så AES-KDF ikke køres to gange), tjekker stream start bytes,
 * og følger de hashede blokke til slutblokken. Passer stream start bytes
 * ikke, var passwordet forkert, og den oprindelige fejl kastes.
 */
object KdbxDecoder {

    data class Decoded(val db: KeePassDatabase, val trimmedTrailingBytes: Int)

    fun decode(bytes: ByteArray, credentials: Credentials): Decoded {
        if (majorVersion(bytes) != 3) {
            return Decoded(KeePassDatabase.decode(bytes.inputStream(), credentials), 0)
        }
        val kdf = AesKdfOnce()
        try {
            return Decoded(KeePassDatabase.decode(bytes.inputStream(), credentials, kdfProvider = kdf), 0)
        } catch (e: CryptoError.InvalidKey) {
            val transformed = kdf.last ?: throw e
            val end = kdbx3End(bytes, transformed) ?: throw e
            if (end >= bytes.size) throw e
            val db = KeePassDatabase.decode(bytes.copyOf(end).inputStream(), credentials, kdfProvider = kdf)
            return Decoded(db, bytes.size - end)
        }
    }

    private fun majorVersion(bytes: ByteArray): Int =
        if (bytes.size < 12) -1
        else ByteBuffer.wrap(bytes, 10, 2).order(ByteOrder.LITTLE_ENDIAN).short.toInt()

    /**
     * AES-KDF, den eneste nøgleudledning KDBX 3.x har, med den sidste nøgle
     * husket, så et nyt forsøg ikke koster millioner af runder til.
     * kotpass' egen udgave er intern.
     */
    private class AesKdfOnce : KdfProvider {
        var last: ByteArray? = null
        private var lastFor: Pair<KdfParameters, List<Byte>>? = null

        override fun transformKey(kdfParameters: KdfParameters, compositeKey: ByteArray): ByteArray {
            require(kdfParameters is KdfParameters.Aes) { "KDBX 3.x uses AES-KDF only" }
            val k = kdfParameters to compositeKey.toList()
            last?.let { if (lastFor == k) return it.copyOf() }
            val key = compositeKey.copyOf()
            try {
                val cipher = Cipher.getInstance("AES/ECB/NoPadding")
                cipher.init(Cipher.ENCRYPT_MODE, SecretKeySpec(kdfParameters.seed.toByteArray(), "AES"))
                var rounds = kdfParameters.rounds
                while (rounds > 0UL) {
                    cipher.update(key, 0, 16, key, 0)
                    cipher.update(key, 16, 16, key, 16)
                    rounds--
                }
            } catch (e: GeneralSecurityException) {
                throw CryptoError.InvalidKey("Wrong KDF seed used for decryption.")
            }
            val result = MessageDigest.getInstance("SHA-256").digest(key)
            key.fill(0)
            last = result.copyOf()
            lastFor = k
            return result
        }
    }

    private val AesCipherId = byteArrayOf(
        0x31, 0xc1.toByte(), 0xf2.toByte(), 0xe6.toByte(), 0xbf.toByte(), 0x71, 0x43, 0x50,
        0xbe.toByte(), 0x58, 0x05, 0x21, 0x6a, 0xfc.toByte(), 0x5a, 0xff.toByte(),
    )

    /**
     * Den reelle længde af en KDBX 3.x-fil med AES, eller null hvis filen
     * ikke er det, eller nøglen ikke passer.
     */
    internal fun kdbx3End(bytes: ByteArray, transformedKey: ByteArray): Int? = runCatching {
        val buf = ByteBuffer.wrap(bytes).order(ByteOrder.LITTLE_ENDIAN)
        buf.position(8) // to signaturer
        buf.short // minor
        if (buf.short.toInt() != 3) return null // major
        var cipherId: ByteArray? = null
        var masterSeed: ByteArray? = null
        var iv: ByteArray? = null
        var startBytes: ByteArray? = null
        while (true) {
            val id = buf.get().toInt()
            val len = buf.short.toInt() and 0xFFFF
            val data = ByteArray(len).also { buf.get(it) }
            when (id) {
                0 -> break
                2 -> cipherId = data
                4 -> masterSeed = data
                7 -> iv = data
                9 -> startBytes = data
            }
        }
        if (!AesCipherId.contentEquals(cipherId) || masterSeed == null || iv == null || startBytes == null) {
            return null
        }
        val headerEnd = buf.position()
        val payloadLen = (bytes.size - headerEnd) / 16 * 16
        val masterKey = MessageDigest.getInstance("SHA-256").run {
            update(masterSeed)
            digest(transformedKey)
        }
        val plain = Cipher.getInstance("AES/CBC/NoPadding").run {
            init(Cipher.DECRYPT_MODE, SecretKeySpec(masterKey, "AES"), IvParameterSpec(iv))
            doFinal(bytes, headerEnd, payloadLen)
        }
        if (!plain.copyOf(startBytes.size).contentEquals(startBytes)) return null // forkert password

        val p = ByteBuffer.wrap(plain).order(ByteOrder.LITTLE_ENDIAN)
        p.position(startBytes.size)
        while (true) {
            p.int // blokindeks
            p.position(p.position() + 32) // hash
            val len = p.int
            if (len == 0) break
            if (len < 0) return null
            p.position(p.position() + len)
        }
        val contentLen = p.position()
        val pad = 16 - contentLen % 16
        val paddedLen = contentLen + pad
        if (paddedLen > payloadLen) return null
        for (i in contentLen until paddedLen) if (plain[i].toInt() != pad) return null
        headerEnd + paddedLen
    }.getOrNull()
}
