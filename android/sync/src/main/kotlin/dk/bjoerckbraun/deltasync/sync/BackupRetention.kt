// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.sync

/**
 * Hvilke backups af `.kdbx`-filen der beholdes: de [latest] nyeste, og den
 * nyeste fra hver af de sidste [days] dage (lokal dato). Alt andet slettes.
 *
 * Ren funktion, så reglerne kan testes uden Android. Tider er epoch-millis,
 * og [offsetMillis] giver tidszonens forskydning på et givet tidspunkt
 * (`TimeZone.getDefault()::getOffset` på Android). Ingen java.time: appen
 * understøtter API 23, og java.time kræver API 26.
 */
object BackupRetention {

    private const val DAY = 24L * 60 * 60 * 1000

    fun keep(
        times: Collection<Long>,
        now: Long,
        offsetMillis: (Long) -> Int,
        latest: Int = 5,
        days: Int = 7,
    ): Set<Long> {
        val sorted = times.sortedDescending()
        val kept = sorted.take(latest).toMutableSet()
        val cutoff = now - days * DAY
        sorted
            .filter { it > cutoff }
            .groupBy { (it + offsetMillis(it)) / DAY } // lokal dato (tider er efter 1970)
            .values
            .forEach { kept += it.first() } // nyeste den dag
        return kept
    }
}
