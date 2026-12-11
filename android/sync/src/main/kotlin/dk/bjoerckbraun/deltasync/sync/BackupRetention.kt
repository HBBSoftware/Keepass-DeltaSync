// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.sync

import java.time.Duration
import java.time.Instant
import java.time.ZoneId

/**
 * Hvilke backups af `.kdbx`-filen der beholdes: de [latest] nyeste, og den
 * nyeste fra hver af de sidste [days] dage (lokal dato). Alt andet slettes.
 *
 * Ren funktion, så reglerne kan testes uden Android.
 */
object BackupRetention {

    fun keep(
        times: Collection<Instant>,
        now: Instant,
        zone: ZoneId,
        latest: Int = 5,
        days: Long = 7,
    ): Set<Instant> {
        val sorted = times.sortedDescending()
        val kept = sorted.take(latest).toMutableSet()
        val cutoff = now.minus(Duration.ofDays(days))
        sorted
            .filter { it > cutoff }
            .groupBy { it.atZone(zone).toLocalDate() }
            .values
            .forEach { kept += it.first() } // nyeste den dag
        return kept
    }
}
