// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync.sync

import org.junit.jupiter.api.Test
import java.time.Instant
import java.util.TimeZone
import kotlin.test.assertEquals

class BackupRetentionTest {
    private val tz = TimeZone.getTimeZone("Europe/Copenhagen")
    private val offset: (Long) -> Int = tz::getOffset
    private fun t(s: String) = Instant.parse(s).toEpochMilli()
    private val now = t("2026-12-11T12:00:00Z")

    @Test
    fun `keeps the five newest`() {
        val times = (0 until 8).map { now - 60_000L * it }
        assertEquals(times.take(5).toSet(), BackupRetention.keep(times, now, offset))
    }

    @Test
    fun `keeps the newest of each of the last seven days`() {
        val times = listOf(
            // i dag: seks stk., de fem nyeste beholdes
            t("2026-12-11T11:00:00Z"), t("2026-12-11T10:00:00Z"), t("2026-12-11T09:00:00Z"),
            t("2026-12-11T08:00:00Z"), t("2026-12-11T07:00:00Z"), t("2026-12-11T06:00:00Z"),
            // i går: to, kun den nyeste
            t("2026-12-10T20:00:00Z"), t("2026-12-10T08:00:00Z"),
            // for fem dage siden
            t("2026-12-06T10:00:00Z"),
            // for ti dage siden: for gammel
            t("2026-12-01T10:00:00Z"),
        )
        assertEquals(
            setOf(
                t("2026-12-11T11:00:00Z"), t("2026-12-11T10:00:00Z"), t("2026-12-11T09:00:00Z"),
                t("2026-12-11T08:00:00Z"), t("2026-12-11T07:00:00Z"),
                t("2026-12-10T20:00:00Z"), t("2026-12-06T10:00:00Z"),
            ),
            BackupRetention.keep(times, now, offset),
        )
    }

    @Test
    fun `old backups survive while they are among the five newest`() {
        val times = listOf(t("2026-11-01T10:00:00Z"), t("2026-10-01T10:00:00Z"))
        assertEquals(times.toSet(), BackupRetention.keep(times, now, offset))
    }

    @Test
    fun `days follow the local date`() {
        // 23:30 UTC den 9. er 00:30 den 10. i København: samme dag som 10:00 den 10.
        val times = listOf(t("2026-12-10T10:00:00Z"), t("2026-12-09T23:30:00Z"))
        assertEquals(
            setOf(t("2026-12-10T10:00:00Z")),
            BackupRetention.keep(times, now, offset, latest = 0),
        )
    }
}
