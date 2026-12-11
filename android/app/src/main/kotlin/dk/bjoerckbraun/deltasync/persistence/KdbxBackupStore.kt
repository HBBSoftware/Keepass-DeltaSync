// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.persistence

import android.content.Context
import dk.bjoerckbraun.deltasync.sync.BackupRetention
import java.io.File
import java.security.MessageDigest
import java.util.TimeZone

/**
 * Kopier af `.kdbx`-filen, taget lige før appen overskriver den.
 *
 * Ligger i appens egen mappe: kræver ingen tilladelser og virker uanset
 * hvilken udbyder filen ligger hos. `allowBackup="false"`, så de følger ikke
 * med i Googles cloud-backup. Kopierne er bytes for bytes som filen var, og
 * altså krypteret med det master password databasen havde dengang.
 *
 * Filnavn: `<epoch-millis>_<databasens filnavn>`. Ingen java.time her:
 * appen understøtter API 23, og java.time kræver API 26.
 */
class KdbxBackupStore(context: Context) {

    data class Backup(val file: File, val takenAtMillis: Long, val kdbxName: String) {
        val size: Long get() = file.length()
    }

    private val dir = File(context.filesDir, "kdbx-backups")

    /**
     * Gem [bytes] som backup. Er de identiske med den nyeste backup, gemmes
     * intet. Rydder op efter [BackupRetention] bagefter.
     */
    fun save(bytes: ByteArray, kdbxName: String, now: Long = System.currentTimeMillis()) {
        if (bytes.isEmpty()) return
        dir.mkdirs()
        val newest = list().firstOrNull()
        if (newest != null && sha256(newest.file.readBytes()).contentEquals(sha256(bytes))) return

        val safeName = kdbxName.replace(Regex("[^A-Za-z0-9._-]"), "_").ifEmpty { "database.kdbx" }
        val target = File(dir, "${now}_$safeName")
        val tmp = File(dir, target.name + ".tmp")
        tmp.writeBytes(bytes)
        if (!tmp.renameTo(target)) {
            tmp.delete()
            return
        }
        prune(now)
    }

    /** Nyeste først. */
    fun list(): List<Backup> =
        (dir.listFiles() ?: emptyArray())
            .filter { it.isFile && !it.name.endsWith(".tmp") }
            .mapNotNull { f ->
                val millis = f.name.substringBefore('_').toLongOrNull() ?: return@mapNotNull null
                Backup(f, millis, f.name.substringAfter('_'))
            }
            .sortedByDescending { it.takenAtMillis }

    private fun prune(now: Long) {
        val all = list()
        val tz = TimeZone.getDefault()
        val keep = BackupRetention.keep(all.map { it.takenAtMillis }, now, tz::getOffset)
        all.filter { it.takenAtMillis !in keep }.forEach { it.file.delete() }
    }

    private fun sha256(b: ByteArray) = MessageDigest.getInstance("SHA-256").digest(b)
}
