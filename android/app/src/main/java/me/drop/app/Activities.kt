package me.drop.app

import android.Manifest
import android.annotation.SuppressLint
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.widget.Toast
import androidx.activity.ComponentActivity
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.PickVisualMediaRequest
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.core.content.IntentCompat
import androidx.core.content.pm.ShortcutManagerCompat
import kotlin.concurrent.thread

private fun ComponentActivity.background(work: () -> Unit, after: (ok: Boolean) -> Unit = {}) {
    val app = applicationContext
    thread {
        val error = try { work(); null } catch (e: Exception) { (e as? HubError)?.message ?: "Could not do that. Is Tailscale on?" }
        runOnUiThread {
            if (error != null) Toast.makeText(app, error, Toast.LENGTH_LONG).show()
            after(error == null)
        }
    }
}

/** Opens the files once per device, as each transfer closes its own. */
private fun Phone.sendFiles(to: Collection<String>, uris: List<Uri>) {
    for (d in to) {
        val open = ArrayList<Source>()
        try {
            uris.forEach { open += open(it) }
        } catch (e: Exception) {
            open.forEach { it.close() }
            throw HubError(0, "Could not read that file")
        }
        engine.send(d, open)
    }
}

class MainActivity : ComponentActivity() {
    private var target by mutableStateOf<String?>(null)
    private var sendingTo: String? = null
    private var resumed by mutableIntStateOf(0)

    private val files = registerForActivityResult(ActivityResultContracts.OpenMultipleDocuments(), ::picked)
    private val photos = registerForActivityResult(ActivityResultContracts.PickMultipleVisualMedia(), ::picked)
    private val askNotify = registerForActivityResult(ActivityResultContracts.RequestPermission()) { ok ->
        if (!ok) startActivity(Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).putExtra(Settings.EXTRA_APP_PACKAGE, packageName))
    }

    private fun picked(uris: List<Uri>) {
        val to = sendingTo ?: return
        if (uris.isNotEmpty()) background({ phone.sendFiles(listOf(to), uris) })
    }

    override fun onSaveInstanceState(out: Bundle) { super.onSaveInstanceState(out); out.putString("to", sendingTo) }
    override fun onNewIntent(intent: Intent) { super.onNewIntent(intent); target = intent.getStringExtra("device") }
    override fun onResume() { super.onResume(); DropService.start(this); phone.engine.kick(false); resumed++ }

    @SuppressLint("BatteryLife")
    private fun cards(s: Snapshot) = buildList {
        if (!Notes.allowed(this@MainActivity)) add(Card("Allow notifications to hear when files arrive", "Allow") { if (Build.VERSION.SDK_INT >= 33) askNotify.launch(Manifest.permission.POST_NOTIFICATIONS) })
        if (!getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(packageName))
            add(Card("Let Drop run in the background so files arrive while the screen is off", "Allow") { startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:$packageName"))) })
        if (s.appVersion > BuildConfig.VERSION_CODE) add(Card("A new version of Drop is ready", "Download") { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(phone.hub + "/dl/drop.apk"))) })
    }

    private fun tryOpen(i: Intent) {
        try { startActivity(i) } catch (_: Exception) { Toast.makeText(this, "No app here can open that. It is in Downloads/Drop.", Toast.LENGTH_LONG).show() }
    }

    @OptIn(ExperimentalMaterial3Api::class)
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        sendingTo = savedInstanceState?.getString("to")
        if (savedInstanceState == null) target = intent.getStringExtra("device")
        setContent {
            DropTheme {
                val s = phone.state
                var renaming by remember { mutableStateOf(false) }
                var server by remember { mutableStateOf(false) }
                if (server || phone.hub.isEmpty()) {
                    BackHandler(server) { server = false }
                    Setup(phone.hub) { typed -> phone.useHub(typed).also { if (it) { server = false; DropService.start(this) } } }
                    return@DropTheme
                }
                val cards = remember(resumed, s.appVersion) { cards(s) }
                Home(s, cards, { Notes.isLink(it.text) || (it.to == s.me?.id && it.files.size == 1 && phone.savedFile(it.id) != null) }, Actions(
                    device = { target = it.id }, rename = { renaming = true },
                    cancel = { phone.engine.cancel(it.id) },
                    clear = { t -> background({ phone.engine.clear(t.id); phone.forget(t.id) }) },
                    open = { t ->
                        if (t.text.isNotEmpty()) tryOpen(Intent(Intent.ACTION_VIEW, Uri.parse(t.text)))
                        else phone.savedFile(t.id)?.let { tryOpen(Notes.view(it, contentResolver.getType(it))) }
                    },
                    copy = { getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText("Drop", it.text)) },
                    server = { server = true },
                ))
                s.others.firstOrNull { it.id == target }?.let { d ->
                    ModalBottomSheet({ target = null }) {
                        ComposeSheet(d,
                            photos = { sendingTo = d.id; target = null; photos.launch(PickVisualMediaRequest(ActivityResultContracts.PickVisualMedia.ImageAndVideo)) },
                            files = { sendingTo = d.id; target = null; files.launch(arrayOf("*/*")) },
                            text = { t -> background({ phone.engine.sendText(d.id, t) }) { if (it) target = null } })
                    }
                }
                if (renaming) {
                    var name by remember { mutableStateOf(s.me?.name ?: "") }
                    AlertDialog({ renaming = false }, title = { Text("Name this device") }, text = { OutlinedTextField(name, { name = it }, singleLine = true) },
                        confirmButton = { TextButton({ background({ phone.engine.rename(name) }) { if (it) renaming = false } }) { Text("Save") } },
                        dismissButton = { TextButton({ renaming = false }) { Text("Cancel") } })
                }
            }
        }
    }
}

class ShareActivity : ComponentActivity() {
    @OptIn(ExperimentalMaterial3Api::class)
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        DropService.start(this)
        phone.engine.kick(false)
        val uris = if (intent.action == Intent.ACTION_SEND_MULTIPLE) IntentCompat.getParcelableArrayListExtra(intent, Intent.EXTRA_STREAM, Uri::class.java).orEmpty()
            else listOfNotNull(IntentCompat.getParcelableExtra(intent, Intent.EXTRA_STREAM, Uri::class.java))
        val text = intent.getCharSequenceExtra(Intent.EXTRA_TEXT)?.toString().orEmpty()
        if (uris.isEmpty() && text.isBlank()) return finish()

        var busy by mutableStateOf(false)
        val send = { to: Set<String> ->
            busy = true
            background({ if (uris.isNotEmpty()) phone.sendFiles(to, uris) else to.forEach { phone.engine.sendText(it, text) } }) { ok ->
                busy = false
                if (ok) {
                    Toast.makeText(applicationContext, "Sending. Progress is in your notifications.", Toast.LENGTH_SHORT).show()
                    finish()
                }
            }
        }
        // Picked straight from the share sheet: no second question.
        val direct = intent.getStringExtra(Intent.EXTRA_SHORTCUT_ID)
        if (direct != null && savedInstanceState == null) {
            ShortcutManagerCompat.reportShortcutUsed(this, direct)
            send(setOf(direct))
        }
        val what = when { uris.size > 1 -> "${uris.size} files"; uris.size == 1 -> "file"; Notes.isLink(text) -> "link"; else -> "text" }
        setContent { DropTheme { ModalBottomSheet({ finish() }) { ShareSheet(what, phone.state, busy, send) } } }
    }
}
