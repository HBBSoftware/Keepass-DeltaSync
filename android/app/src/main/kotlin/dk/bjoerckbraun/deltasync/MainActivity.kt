// SPDX-License-Identifier: GPL-3.0-or-later
package dk.bjoerckbraun.deltasync

import android.text.format.DateUtils
import dk.bjoerckbraun.deltasync.ui.applySystemAndImeInsets
import android.content.Intent
import android.os.Bundle
import android.view.View
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.biometric.BiometricManager
import androidx.biometric.BiometricPrompt
import androidx.core.content.ContextCompat
import androidx.fragment.app.FragmentActivity
import androidx.lifecycle.lifecycleScope
import app.keemobile.kotpass.cryptography.EncryptedValue
import app.keemobile.kotpass.database.Credentials
import app.keemobile.kotpass.errors.CryptoError
import com.google.android.material.button.MaterialButton
import com.google.android.material.card.MaterialCardView
import com.google.android.material.dialog.MaterialAlertDialogBuilder
import com.google.android.material.materialswitch.MaterialSwitch
import com.google.android.material.textfield.TextInputEditText
import com.google.android.material.textfield.TextInputLayout
import dk.bjoerckbraun.deltasync.api.ApiClient
import dk.bjoerckbraun.deltasync.persistence.AutoSyncSettingsStore
import dk.bjoerckbraun.deltasync.persistence.DatabaseConfigStore
import dk.bjoerckbraun.deltasync.persistence.DataStoreSyncStatePersistence
import dk.bjoerckbraun.deltasync.persistence.EncryptedPassphraseStore
import dk.bjoerckbraun.deltasync.persistence.KeystoreTokenStore
import dk.bjoerckbraun.deltasync.persistence.KdbxBackupStore
import dk.bjoerckbraun.deltasync.persistence.SafKdbxFile
import dk.bjoerckbraun.deltasync.persistence.KnownKeyStore
import dk.bjoerckbraun.deltasync.persistence.LastSyncStore
import dk.bjoerckbraun.deltasync.persistence.SyncProbeStore
import dk.bjoerckbraun.deltasync.sync.GomobileCryptoSession
import dk.bjoerckbraun.deltasync.worker.SyncProbe
import dk.bjoerckbraun.deltasync.sync.SyncProgressEvent
import dk.bjoerckbraun.deltasync.sync.SyncProgressListener
import dk.bjoerckbraun.deltasync.sync.Synchronizer
import dk.bjoerckbraun.deltasync.sync.TokenStore
import dk.bjoerckbraun.deltasync.worker.SyncWorker
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/**
 * Hovedindgangs-Activity. Viser nuværende status (enrolled, konfigureret),
 * tilbyder enrollment + setup-flow ved første kørsel, og når begge dele
 * er på plads: en "Sync now"-knap der prompter for masterpassword.
 *
 * Alle bruger-synlige strenge ligger i strings.xml så UI'en kan vises
 * på engelsk (default) eller dansk (values-da/) afhængig af enheds-sproget.
 */
class MainActivity : FragmentActivity() {

    private lateinit var tokenStore: TokenStore
    private lateinit var configStore: DatabaseConfigStore
    private lateinit var passphraseStore: EncryptedPassphraseStore
    private lateinit var autoSyncSettings: AutoSyncSettingsStore
    private lateinit var probeStore: SyncProbeStore
    private lateinit var lastSyncStore: LastSyncStore

    /** Sikrer at foreground-sync ved app-åbning kun trigges én gang pr. instans. */
    private var foregroundSyncTriggered = false

    private lateinit var statusText: TextView
    private lateinit var lastSyncText: TextView
    private lateinit var deviceFingerprintText: TextView
    private lateinit var versionText: TextView
    private lateinit var enrollButton: MaterialButton
    private lateinit var setupButton: MaterialButton
    private lateinit var syncNowButton: MaterialButton
    private lateinit var shareButton: MaterialButton
    private lateinit var backupsButton: MaterialButton
    private lateinit var unenrollButton: MaterialButton
    private lateinit var serverRequiredCard: MaterialCardView
    private lateinit var autoSyncCard: MaterialCardView
    private lateinit var autoSyncSwitch: MaterialSwitch
    private lateinit var autoSyncIntervalRow: TextView
    private lateinit var syncProgressBar: ProgressBar
    private lateinit var syncProgressText: TextView

    private val enrollLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult(),
    ) { result -> if (result.resultCode == RESULT_OK) refreshStatus() }

    /** Backuppen brugeren valgte at gemme, mens filvælgeren er åben. */
    private var backupToExport: KdbxBackupStore.Backup? = null

    private val exportBackupLauncher = registerForActivityResult(
        ActivityResultContracts.CreateDocument("application/octet-stream"),
    ) { uri ->
        val backup = backupToExport
        backupToExport = null
        if (uri == null || backup == null) return@registerForActivityResult
        val ok = runCatching {
            contentResolver.openOutputStream(uri, "wt")!!.use { out ->
                backup.file.inputStream().use { it.copyTo(out) }
            }
        }
        if (ok.isSuccess) {
            MaterialAlertDialogBuilder(this)
                .setTitle(R.string.backup_saved_title)
                .setMessage(R.string.backup_saved_message)
                .setPositiveButton(android.R.string.ok, null)
                .show()
        } else {
            android.util.Log.w("MainActivity", "backup export failed", ok.exceptionOrNull())
            Toast.makeText(this, R.string.backup_save_failed, Toast.LENGTH_LONG).show()
        }
    }

    private val setupLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult(),
    ) { result -> if (result.resultCode == RESULT_OK) refreshStatus() }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_main)
        applySystemAndImeInsets()

        tokenStore = KeystoreTokenStore(applicationContext)
        configStore = DatabaseConfigStore(applicationContext)
        passphraseStore = EncryptedPassphraseStore(applicationContext)
        autoSyncSettings = AutoSyncSettingsStore(applicationContext)
        probeStore = SyncProbeStore(applicationContext)
        lastSyncStore = LastSyncStore(applicationContext)

        statusText = findViewById(R.id.statusText)
        lastSyncText = findViewById(R.id.lastSyncText)
        deviceFingerprintText = findViewById(R.id.deviceFingerprintText)
        versionText = findViewById(R.id.versionText)
        enrollButton = findViewById(R.id.enrollButton)
        setupButton = findViewById(R.id.setupButton)
        syncNowButton = findViewById(R.id.syncNowButton)
        shareButton = findViewById(R.id.shareButton)
        backupsButton = findViewById(R.id.backupsButton)
        unenrollButton = findViewById(R.id.unenrollButton)
        serverRequiredCard = findViewById(R.id.serverRequiredCard)
        autoSyncCard = findViewById(R.id.autoSyncCard)
        autoSyncSwitch = findViewById(R.id.autoSyncSwitch)
        autoSyncIntervalRow = findViewById(R.id.autoSyncIntervalRow)
        syncProgressBar = findViewById(R.id.syncProgressBar)
        syncProgressText = findViewById(R.id.syncProgressText)

        val schemaVersion = runCatching { mobile.Mobile.SchemaVersion.toInt() }.getOrElse { 0 }
        versionText.text = getString(R.string.version_footer, BuildConfig.VERSION_NAME, schemaVersion)

        enrollButton.setOnClickListener {
            enrollLauncher.launch(Intent(this, EnrollActivity::class.java))
        }

        setupButton.setOnClickListener {
            setupLauncher.launch(Intent(this, SetupActivity::class.java))
        }

        syncNowButton.setOnClickListener {
            promptPassphraseAndSync()
        }

        shareButton.setOnClickListener {
            startActivity(Intent(this, ShareActivity::class.java))
        }

        backupsButton.setOnClickListener { showBackups() }

        // Bekræftelse først: knappen sidder under de daglige handlinger, og et
        // fejlramt tryk kaster enhedens token væk. Det kan ikke fortrydes fra
        // telefonen — der skal et nyt enrollment-token til fra serverens
        // administrator, før enheden kan komme med igen.
        unenrollButton.setOnClickListener {
            MaterialAlertDialogBuilder(this)
                .setTitle(R.string.unenroll_confirm_title)
                .setMessage(R.string.unenroll_confirm_message)
                .setNegativeButton(android.R.string.cancel, null)
                .setPositiveButton(R.string.unenroll_confirm_action) { _, _ -> unenroll() }
                .show()
        }

        // Klik (ikke checked-change) så programmatiske opdateringer i
        // refreshStatus() ikke selv trigger enable/disable-flowet.
        autoSyncSwitch.setOnClickListener {
            if (autoSyncSwitch.isChecked) enableAutoSync() else disableAutoSync()
        }

        autoSyncIntervalRow.setOnClickListener { showIntervalDialog() }
    }

    override fun onResume() {
        super.onResume()
        refreshStatus()
    }

    /**
     * Liste over backups af .kdbx-filen. Valg af én åbner Androids
     * filvælger, så den kan gemmes et sted, KeePassDX kan åbne den fra.
     * Ingen gendannelse oven i den rigtige fil: for let at overskrive noget
     * nyere.
     */
    private fun showBackups() {
        val backups = KdbxBackupStore(applicationContext).list()
        if (backups.isEmpty()) return
        val labels = backups.map { b ->
            val time = DateUtils.formatDateTime(
                this, b.takenAt.toEpochMilli(),
                DateUtils.FORMAT_SHOW_DATE or DateUtils.FORMAT_SHOW_TIME or DateUtils.FORMAT_SHOW_YEAR,
            )
            "$time · ${android.text.format.Formatter.formatShortFileSize(this, b.size)}\n${b.kdbxName}"
        }.toTypedArray()
        MaterialAlertDialogBuilder(this)
            .setTitle(R.string.backups_title)
            .setItems(labels) { _, i ->
                val b = backups[i]
                backupToExport = b
                val stamp = java.time.format.DateTimeFormatter.ofPattern("yyyy-MM-dd-HHmm")
                    .withZone(java.time.ZoneId.systemDefault())
                    .format(b.takenAt)
                exportBackupLauncher.launch("${b.kdbxName.removeSuffix(".kdbx")}-backup-$stamp.kdbx")
            }
            .setNegativeButton(android.R.string.cancel, null)
            .show()
    }

    private fun refreshStatus() {
        val credentials = tokenStore.load()
        val config = configStore.load()
        renderDeviceFingerprint(credentials)
        // Uafhængigt af tilstanden: backups kan være nyttige, også efter
        // databasen er fjernet fra appen.
        backupsButton.visibility =
            if (KdbxBackupStore(applicationContext).list().isEmpty()) View.GONE else View.VISIBLE

        when {
            credentials == null -> {
                statusText.text = getString(R.string.status_not_enrolled)
                lastSyncText.visibility = View.GONE
                enrollButton.visibility = View.VISIBLE
                setupButton.visibility = View.GONE
                syncNowButton.visibility = View.GONE
                shareButton.visibility = View.GONE
                unenrollButton.visibility = View.GONE
                serverRequiredCard.visibility = View.VISIBLE
                autoSyncCard.visibility = View.GONE
            }

            config == null -> {
                statusText.text = getString(
                    R.string.status_enrolled_no_db_format,
                    credentials.serverUrl,
                    credentials.deviceId.take(8),
                )
                lastSyncText.visibility = View.GONE
                enrollButton.visibility = View.GONE
                setupButton.visibility = View.VISIBLE
                syncNowButton.visibility = View.GONE
                shareButton.visibility = View.GONE
                unenrollButton.visibility = View.VISIBLE
                serverRequiredCard.visibility = View.GONE
                autoSyncCard.visibility = View.GONE
            }

            else -> {
                statusText.text = getString(
                    R.string.status_ready_format,
                    credentials.serverUrl,
                    credentials.deviceId.take(8),
                    config.kdbxName,
                    config.databaseId.take(8),
                )
                renderLastSync(config.databaseId)
                enrollButton.visibility = View.GONE
                setupButton.visibility = View.GONE
                syncNowButton.visibility = View.VISIBLE
                syncNowButton.isEnabled = true
                shareButton.visibility = View.VISIBLE
                unenrollButton.visibility = View.VISIBLE
                serverRequiredCard.visibility = View.GONE
                autoSyncCard.visibility = View.VISIBLE
                updateAutoSyncUi(config.databaseId)
                maybeForegroundSync(config)
            }
        }
    }

    /**
     * Viser hvornår denne enhed sidst synkroniserede. Formateres med
     * [DateUtils.getRelativeDateTimeString], som selv vælger "I dag 09.14",
     * "I går 22.03" eller en fuld dato efter alder, på enhedens eget sprog og
     * i dens eget klokkeslætsformat — det er ikke noget vi skal bygge selv.
     */
    private fun renderLastSync(databaseId: String) {
        val at = lastSyncStore.load(databaseId)
        lastSyncText.visibility = View.VISIBLE
        lastSyncText.text = when {
            at == null -> getString(R.string.last_sync_never)

            // Under et minut siger getRelativeDateTimeString "for 0 minutter
            // siden", som læser forkert netop når svaret er bedst muligt. Den
            // laveste opløsning den tilbyder er minuttet, så tilfældet skal
            // fanges her.
            System.currentTimeMillis() - at < DateUtils.MINUTE_IN_MILLIS ->
                getString(
                    R.string.last_sync_format,
                    getString(R.string.last_sync_just_now),
                )

            else -> getString(
                R.string.last_sync_format,
                DateUtils.getRelativeDateTimeString(
                    this,
                    at,
                    DateUtils.MINUTE_IN_MILLIS,
                    DateUtils.WEEK_IN_MILLIS,
                    0,
                ),
            )
        }
    }

    /**
     * Ved app-åbning (én gang pr. instans): hvis auto-sync er slået til, kør
     * den billige probe på en baggrunds-tråd og synk KUN hvis noget faktisk er
     * ændret — så data er friske når du åbner appen, uden at flashe progress
     * eller dekode filen på et tomt tjek. Er auto-sync slået fra (intet husket
     * password), gør vi intet (vi vil ikke auto-prompte for password ved åbning).
     */
    private fun maybeForegroundSync(config: DatabaseConfigStore.DatabaseConfig) {
        if (foregroundSyncTriggered) return
        val passphrase = passphraseStore.load(config.databaseId) ?: return
        val credentials = tokenStore.load() ?: return
        foregroundSyncTriggered = true

        lifecycleScope.launch {
            val skip = withContext(Dispatchers.IO) {
                runCatching {
                    val api = ApiClient(credentials.serverUrl, credentials.deviceToken)
                    val lastSeq = DataStoreSyncStatePersistence(applicationContext)
                        .load(config.databaseId).lastSeq
                    SyncProbe.nothingToSync(
                        api = api,
                        databaseId = config.databaseId,
                        lastSeq = lastSeq,
                        current = SafKdbxFile(applicationContext, config.uri).fingerprint(),
                        saved = probeStore.load(config.databaseId),
                    )
                    // Probe-fejl (fx netværk) → vær stille; skip (true).
                }.getOrDefault(true)
            }
            if (skip) {
                // Samme regel som i SyncWorker: et tjek uden ændringer tæller
                // som en kørsel, ellers ser et roligt døgn ud som en fejl.
                lastSyncStore.save(config.databaseId)
                refreshStatus()
            } else {
                runSync(passphrase, persistOnSuccess = false, showResultDialog = false)
            }
        }
    }

    /**
     * Spejler auto-sync-kortets tilstand fra de underliggende stores. Om
     * baggrunds-sync er tændt afledes af om der findes et husket password for
     * [databaseId] — password og periodisk worker tændes/slukkes altid sammen.
     * Switchen sættes uden at trigge dens listener (vi bruger setOnClickListener,
     * så kun bruger-tap kører enable/disable).
     */
    private fun updateAutoSyncUi(databaseId: String) {
        val enabled = passphraseStore.load(databaseId) != null
        autoSyncSwitch.isChecked = enabled
        autoSyncIntervalRow.visibility = if (enabled) View.VISIBLE else View.GONE
        autoSyncIntervalRow.text =
            getString(R.string.auto_sync_interval_row, autoSyncSettings.intervalMinutes)
    }

    /**
     * Bruger slog auto-sync til: bekræft identitet én gang, bed om password,
     * og kør en sync der ved succes gemmer passwordet og tænder den periodiske
     * worker (selve persisteringen sker i [runSync] med persistOnSuccess=true,
     * så vi aldrig gemmer et forkert password). Annullerer brugeren undervejs,
     * ruller [refreshStatus] switchen tilbage til fra.
     */
    private fun enableAutoSync() {
        confirmIdentityThen(
            onConfirmed = {
                promptPassword { passphrase ->
                    runSync(passphrase, persistOnSuccess = true)
                }
                // Promptet er asynkront; hvis brugeren annullerer det sætter
                // refreshStatus() (ved næste onResume / efter sync) switchen
                // korrekt. Sæt den tilbage nu så den ikke står tændt mens
                // dialogen er åben uden at noget er gemt endnu.
                refreshStatus()
            },
            onDeclined = {
                Toast.makeText(this, R.string.remember_not_confirmed, Toast.LENGTH_SHORT).show()
                refreshStatus()
            },
        )
    }

    /**
     * Kaster alt hvad der binder telefonen til serveren væk: enheds-token,
     * databasevalg, husket password, probe-fingeraftryk og synk-tidspunkt.
     * Den lokale .kdbx-fil røres ikke — den ligger i brugerens eget drev og
     * er ikke vores at slette.
     */
    private fun unenroll() {
        tokenStore.clear()
        configStore.clear()
        passphraseStore.clear()
        probeStore.clear()
        lastSyncStore.clear()
        KnownKeyStore(applicationContext).clear()
        SyncWorker.cancelPeriodic(applicationContext)
        refreshStatus()
    }

    /**
     * Denne enheds nøgleaftryk. Den der deler en database med os, ser et
     * aftryk som serveren har leveret og skal sammenligne det med dette — læst
     * op ad en kanal serveren ikke styrer. Kun vist når enheden er tilmeldt.
     */
    private fun renderDeviceFingerprint(credentials: TokenStore.Credentials?) {
        val fp = credentials?.let {
            runCatching {
                GomobileCryptoSession.keyFingerprint(
                    GomobileCryptoSession.publicKeyFromPrivate(it.devicePrivateKey),
                )
            }.getOrNull()
        }
        if (fp == null) {
            deviceFingerprintText.visibility = View.GONE
            return
        }
        deviceFingerprintText.text = getString(R.string.device_fingerprint_format, fp)
        deviceFingerprintText.visibility = View.VISIBLE
    }

    /** Bruger slog auto-sync fra: ryd det gemte password og stop worker'en. */
    private fun disableAutoSync() {
        passphraseStore.clear()
        probeStore.clear()
        SyncWorker.cancelPeriodic(applicationContext)
        Toast.makeText(this, R.string.auto_sync_disabled, Toast.LENGTH_SHORT).show()
        refreshStatus()
    }

    /** Lader brugeren vælge sync-intervallet (15/30/60 min). */
    private fun showIntervalDialog() {
        val options = AutoSyncSettingsStore.ALLOWED_INTERVALS
        val labels = options
            .map { getString(R.string.auto_sync_interval_option, it) }
            .toTypedArray()
        val current = options.indexOf(autoSyncSettings.intervalMinutes).coerceAtLeast(0)

        MaterialAlertDialogBuilder(this)
            .setTitle(R.string.auto_sync_interval_dialog_title)
            .setSingleChoiceItems(labels, current) { dialog, which ->
                val chosen = options[which]
                autoSyncSettings.intervalMinutes = chosen
                // Kører auto-sync allerede, gen-enqueue med det nye interval
                // (UPDATE-policy erstatter den eksisterende periodiske worker).
                val config = configStore.load()
                if (config != null && passphraseStore.load(config.databaseId) != null) {
                    SyncWorker.enqueuePeriodic(applicationContext, chosen.toLong())
                }
                refreshStatus()
                dialog.dismiss()
            }
            .setNegativeButton(android.R.string.cancel, null)
            .show()
    }

    private fun promptPassphraseAndSync() {
        val config = configStore.load() ?: return

        // Husket (Keystore-krypteret) → spring dialogen over og sync direkte.
        passphraseStore.load(config.databaseId)?.let { runSync(it, persistOnSuccess = false); return }

        promptPassword { passphrase -> runSync(passphrase, persistOnSuccess = false) }
    }

    /**
     * Viser én password-dialog og kalder [onEntered] med et ikke-tomt
     * password. Bruges både af manuel "Sync nu" og af enable-auto-sync-flowet
     * (sidstnævnte har allerede bekræftet identitet og persisterer ved succes).
     */
    private fun promptPassword(onEntered: (String) -> Unit) {
        val input = TextInputEditText(this).apply {
            inputType = android.text.InputType.TYPE_CLASS_TEXT or
                android.text.InputType.TYPE_TEXT_VARIATION_PASSWORD
            hint = getString(R.string.sync_dialog_hint)
        }
        val inputLayout = TextInputLayout(this).apply { addView(input) }
        val container = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(48, 24, 48, 0)
            addView(inputLayout)
        }

        MaterialAlertDialogBuilder(this)
            .setTitle(R.string.sync_dialog_title)
            .setMessage(R.string.sync_dialog_message)
            .setView(container)
            .setNegativeButton(android.R.string.cancel, null)
            .setPositiveButton(R.string.sync_dialog_action) { _, _ ->
                val passphrase = input.text?.toString().orEmpty()
                if (passphrase.isNotEmpty()) onEntered(passphrase)
            }
            .show()
    }

    /**
     * Kører [onConfirmed] efter brugeren har bekræftet sin identitet med
     * biometri eller device-credential (PIN/mønster). Findes ingen af delene
     * på enheden, betragtes handlingen som bekræftet (krypteringen i
     * [EncryptedPassphraseStore] afhænger ikke af biometri — promptet er kun
     * en bevidst opt-in-gate). [onDeclined] kaldes ved annullering/fejl.
     */
    private fun confirmIdentityThen(onConfirmed: () -> Unit, onDeclined: () -> Unit) {
        val authenticators = BiometricManager.Authenticators.BIOMETRIC_WEAK or
            BiometricManager.Authenticators.DEVICE_CREDENTIAL
        if (BiometricManager.from(this).canAuthenticate(authenticators) !=
            BiometricManager.BIOMETRIC_SUCCESS
        ) {
            onConfirmed()
            return
        }

        val prompt = BiometricPrompt(
            this,
            ContextCompat.getMainExecutor(this),
            object : BiometricPrompt.AuthenticationCallback() {
                override fun onAuthenticationSucceeded(result: BiometricPrompt.AuthenticationResult) {
                    onConfirmed()
                }

                override fun onAuthenticationError(errorCode: Int, errString: CharSequence) {
                    onDeclined()
                }
            },
        )
        val info = BiometricPrompt.PromptInfo.Builder()
            .setTitle(getString(R.string.biometric_title))
            .setSubtitle(getString(R.string.biometric_subtitle))
            .setAllowedAuthenticators(authenticators)
            .build()
        prompt.authenticate(info)
    }

    /**
     * Kører én sync. [persistOnSuccess] = true betyder at brugeren har valgt
     * (og bekræftet med biometri) at huske passwordet til baggrunds-sync; vi
     * gemmer det først HER, efter en vellykket sync, og tænder den periodiske
     * WorkManager-sync.
     *
     * [showResultDialog] = false bruges af den stille foreground-sync ved
     * app-åbning: resultatet vises ikke i en dialog (kun et forkert password
     * giver altid feedback, da det slår auto-sync fra).
     */
    private fun runSync(
        passphrase: String,
        persistOnSuccess: Boolean,
        showResultDialog: Boolean = true,
    ) {
        val credentials = tokenStore.load() ?: return
        val config = configStore.load() ?: return
        syncNowButton.isEnabled = false
        showProgress()

        // Listener kaldes fra IO-tråden — marshallér til UI-tråden.
        val progress = SyncProgressListener { event ->
            runOnUiThread { renderProgress(event) }
        }

        lifecycleScope.launch {
            val outcome = withContext(Dispatchers.IO) {
                runCatching {
                    val api = ApiClient(credentials.serverUrl, credentials.deviceToken)
                    val crypto = GomobileCryptoSession.open(passphrase.toByteArray(), config.databaseId)
                    val backups = KdbxBackupStore(applicationContext)
                    val kdbxFile = SafKdbxFile(applicationContext, config.uri) { backups.save(it, config.kdbxName) }
                    val kdbxCredentials = Credentials.from(EncryptedValue.fromString(passphrase))
                    val sync = Synchronizer(
                        kdbxFile = kdbxFile,
                        credentials = kdbxCredentials,
                        api = api,
                        crypto = crypto,
                        persistence = DataStoreSyncStatePersistence(applicationContext),
                        progress = progress,
                    )
                    try {
                        sync.sync(config.databaseId)
                    } finally {
                        crypto.close()
                    }
                }
            }

            syncNowButton.isEnabled = true
            hideProgress()

            outcome.fold(
                onSuccess = { result ->
                    // Passwordet virkede — gem det nu (hvis brugeren valgte at
                    // huske det) og tænd baggrunds-sync.
                    var backgroundEnabled = false
                    if (persistOnSuccess) {
                        passphraseStore.save(config.databaseId, passphrase)
                        SyncWorker.enqueuePeriodic(
                            applicationContext,
                            autoSyncSettings.intervalMinutes.toLong(),
                        )
                        backgroundEnabled = true
                    }
                    val message = getString(
                        R.string.sync_result_format,
                        result.pulledEntries,
                        result.pulledDeletions,
                        result.pushedEntries,
                        result.pushedDeletions,
                        result.newLastSeq,
                    ) + if (backgroundEnabled) {
                        "\n\n" + getString(R.string.background_sync_enabled)
                    } else {
                        ""
                    }
                    // Gem fil-fingeraftrykket (efter en evt. gen-skrivning) så
                    // baggrunds-workerens næste tick kan kortslutte.
                    SafKdbxFile(applicationContext, config.uri).fingerprint()
                        ?.let { probeStore.save(config.databaseId, it) }
                    lastSyncStore.save(config.databaseId)
                    if (showResultDialog) {
                        MaterialAlertDialogBuilder(this@MainActivity)
                            .setTitle(R.string.sync_result_ok_title)
                            .setMessage(message)
                            .setPositiveButton(android.R.string.ok, null)
                            .show()
                    }
                    refreshStatus()
                },
                onFailure = { e ->
                    // Skeln forkert-password fra forbigående fejl. Kun et
                    // *forkert* password (kotpass [CryptoError.InvalidKey] når
                    // HMAC ikke matcher) skal rydde det huskede password og
                    // slå auto-sync fra — ellers ville et server-hik eller en
                    // midlertidig fil-fejl pille ved password og tvinge bruger
                    // til at taste igen "hver gang". Alt andet beholder det
                    // gemte password så næste forsøg/baggrunds-tick kan retrye.
                    // Altid i logcat, så en fejl kan diagnosticeres (#9).
                    android.util.Log.w("MainActivity", "sync failed", e)
                    val wrongPassword = e is CryptoError.InvalidKey
                    if (wrongPassword) {
                        passphraseStore.clear()
                        probeStore.clear()
                        SyncWorker.cancelPeriodic(applicationContext)
                    }
                    // Et forkert password giver ALTID feedback (det slår
                    // auto-sync fra). Andre fejl undertrykkes ved en stille
                    // foreground-sync, så app-åbning ikke popper en dialog.
                    if (wrongPassword || showResultDialog) {
                        MaterialAlertDialogBuilder(this@MainActivity)
                            .setTitle(R.string.sync_result_failed_title)
                            .setMessage(
                                if (wrongPassword) {
                                    getString(R.string.auto_sync_wrong_password)
                                } else {
                                    e.message ?: e::class.simpleName ?: "unknown error"
                                },
                            )
                            .setPositiveButton(android.R.string.ok, null)
                            .show()
                    }
                    refreshStatus()
                },
            )
        }
    }

    private fun showProgress() {
        syncProgressBar.visibility = View.VISIBLE
        syncProgressText.visibility = View.VISIBLE
        syncProgressBar.isIndeterminate = true
        syncProgressText.text = getString(R.string.sync_progress_starting)
    }

    private fun hideProgress() {
        syncProgressBar.visibility = View.GONE
        syncProgressText.visibility = View.GONE
    }

    private fun renderProgress(event: SyncProgressEvent) {
        when (event) {
            is SyncProgressEvent.Loading -> {
                syncProgressBar.isIndeterminate = true
                syncProgressText.text = getString(R.string.sync_progress_opening)
            }
            is SyncProgressEvent.Pulling -> {
                syncProgressBar.isIndeterminate = false
                syncProgressBar.max = event.total
                syncProgressBar.progress = event.current
                syncProgressText.text =
                    getString(R.string.sync_progress_pulling, event.current, event.total)
            }
            is SyncProgressEvent.Writing -> {
                syncProgressBar.isIndeterminate = true
                syncProgressText.text = getString(R.string.sync_progress_saving)
            }
            is SyncProgressEvent.Pushing -> {
                syncProgressBar.isIndeterminate = false
                syncProgressBar.max = event.total
                syncProgressBar.progress = event.current
                syncProgressText.text =
                    getString(R.string.sync_progress_pushing, event.current, event.total)
            }
            is SyncProgressEvent.Done -> {
                syncProgressBar.isIndeterminate = true
                syncProgressText.text = getString(R.string.sync_progress_finishing)
            }
        }
    }
}
