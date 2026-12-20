package me.drop.app

import android.app.Application
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.Network
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.ParcelFileDescriptor
import android.provider.MediaStore
import android.provider.OpenableColumns
import android.webkit.MimeTypeMap
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.core.content.edit
import androidx.core.content.pm.ShortcutInfoCompat
import androidx.core.content.pm.ShortcutManagerCompat
import androidx.core.graphics.drawable.IconCompat
import java.io.File
import java.io.FileInputStream
import java.io.FileOutputStream
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface
import java.nio.ByteBuffer

class App : Application() {
    val phone by lazy { Phone(this) }
}

val Context.phone get() = (applicationContext as App).phone

/** The Android side of the engine: storage, settings and UI state. */
class Phone(private val app: Context) : Platform {
    private val prefs = app.getSharedPreferences("drop", Context.MODE_PRIVATE)
    private val main = Handler(Looper.getMainLooper())

    var state by mutableStateOf(Snapshot())
        private set
    @Volatile var onChange: ((Snapshot) -> Unit)? = null

    /** Empty until the user enters it, unless the app was built for one server. */
    var hub by mutableStateOf(prefs.getString("hub", null) ?: BuildConfig.HUB)
        private set

    init { File(app.cacheDir, "out").deleteRecursively() } // copies from a previous run

    @Volatile var engine = Engine(hub, this, ::tailscaleAddress)
        private set

    init {
        app.getSystemService(ConnectivityManager::class.java).registerDefaultNetworkCallback(object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) = engine.kick(false)
        })
        if (hub.isEmpty()) state = Snapshot(problem = "Open Drop and enter your server's address first")
        else engine.start()
    }

    /** Returns false if [typed] is not an address. */
    fun useHub(typed: String): Boolean {
        val url = hubAddress(typed) ?: return false
        prefs.edit { putString("hub", url) }
        engine.close()
        state = Snapshot()
        hub = url
        engine = Engine(url, this, ::tailscaleAddress).also { it.start() }
        return true
    }

    override fun changed(s: Snapshot) {
        main.post {
            val names = state.others.map { it.id to it.name }
            state = s
            if (s.others.map { it.id to it.name } != names) publishShortcuts(s.others)
            onChange?.invoke(s)
        }
    }

    /** Puts devices straight into Android's share sheet. */
    private fun publishShortcuts(devices: List<Device>) {
        runCatching {
            ShortcutManagerCompat.setDynamicShortcuts(app, devices.take(4).map {
                ShortcutInfoCompat.Builder(app, it.id).setShortLabel(it.name).setLongLived(true)
                    .setIcon(IconCompat.createWithResource(app, R.mipmap.ic_launcher))
                    .setCategories(setOf("me.drop.app.DEVICE"))
                    .setIntent(Intent(app, MainActivity::class.java).setAction(Intent.ACTION_VIEW).putExtra("device", it.id)).build()
            })
        }
    }

    override var sending: Set<String>
        get() = prefs.getStringSet("sending", emptySet())!!.toSet()
        set(v) = prefs.edit(commit = true) { putStringSet("sending", v) }

    // --- receiving into Downloads/Drop ---

    private fun key(id: String, i: Int) = "part:$id:$i"

    override fun sink(id: String, i: Int, name: String): Sink {
        val old = prefs.getString(key(id, i), null)?.let(Uri::parse)
        val (uri, fd) = old?.let { u -> runCatching { u to app.contentResolver.openFileDescriptor(u, "rw")!! }.getOrNull() } ?: run {
            val ext = name.substringAfterLast('.', "").lowercase()
            val mime = MimeTypeMap.getSingleton().getMimeTypeFromExtension(ext) ?: "application/octet-stream"
            val u = app.contentResolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, ContentValues().apply {
                put(MediaStore.MediaColumns.DISPLAY_NAME, name)
                put(MediaStore.MediaColumns.MIME_TYPE, mime)
                put(MediaStore.MediaColumns.RELATIVE_PATH, "Download/Drop")
                put(MediaStore.MediaColumns.IS_PENDING, 1)
            })!!
            u to app.contentResolver.openFileDescriptor(u, "rw")!!
        }
        prefs.edit(commit = true) { putString(key(id, i), uri.toString()) }
        val out = FileOutputStream(fd.fileDescriptor)
        return object : Sink {
            override val have = fd.statSize.coerceAtLeast(0)
            override fun write(at: Long, buf: ByteArray, n: Int) {
                val b = ByteBuffer.wrap(buf, 0, n)
                while (b.hasRemaining()) out.channel.write(b, at + b.position())
            }
            override fun close() { out.close(); fd.close() }
        }
    }

    override fun commit(t: Transfer) {
        val uris = t.files.indices.map { prefs.getString(key(t.id, it), null)!! }
        val done = ContentValues().apply { put(MediaStore.MediaColumns.IS_PENDING, 0) }
        uris.forEach { app.contentResolver.update(Uri.parse(it), done, null, null) }
        prefs.edit(commit = true) {
            t.files.indices.forEach { remove(key(t.id, it)) }
            putStringSet("saved:${t.id}", uris.toSet())
            putString("first:${t.id}", uris.firstOrNull())
        }
    }

    override fun committed(id: String) = prefs.contains("saved:$id")

    fun savedFile(id: String): Uri? = prefs.getString("first:$id", null)?.let(Uri::parse)

    fun forget(id: String) = prefs.edit { remove("saved:$id"); remove("first:$id") }

    override fun discard(id: String, files: Int) {
        prefs.edit(commit = true) {
            for (i in 0 until files) {
                prefs.getString(key(id, i), null)?.let { u -> runCatching { app.contentResolver.delete(Uri.parse(u), null, null) } }
                remove(key(id, i))
            }
        }
    }

    override fun arrived(t: Transfer) = Notes.arrived(app, t, savedFile(t.id))

    // --- sending ---

    /**
     * Opens a shared file at once and holds it open: Android withdraws our
     * right to the address when the share screen closes, but not an open file.
     */
    fun open(uri: Uri): Source {
        // A shared file:// address could point into our own private storage.
        require(uri.scheme == "content") { "unsupported file" }
        var name: String? = null
        app.contentResolver.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use { if (it.moveToFirst()) name = it.getString(0) }
        val title = name ?: uri.lastPathSegment ?: "file"
        val fd = runCatching { app.contentResolver.openFileDescriptor(uri, "r") }.getOrNull()
        if (fd != null && fd.statSize >= 0) {
            val s = FdSource(title, fd, null)
            if (s.size == 0L || runCatching { s.read(0, ByteArray(1)) }.isSuccess) return s
            s.close()
        } else fd?.close()
        // Streamed from a cloud app: take a copy, because sending needs the size and resuming.
        val copy = File(File(app.cacheDir, "out").apply { mkdirs() }, Engine.token())
        try {
            app.contentResolver.openInputStream(uri)!!.use { i -> copy.outputStream().use { i.copyTo(it) } }
            return FdSource(title, ParcelFileDescriptor.open(copy, ParcelFileDescriptor.MODE_READ_ONLY), copy)
        } catch (e: Exception) {
            copy.delete()
            throw e
        }
    }

    private class FdSource(override val name: String, private val fd: ParcelFileDescriptor, private val temp: File?) : Source {
        override val size = fd.statSize
        private val input = FileInputStream(fd.fileDescriptor)
        override fun read(at: Long, buf: ByteArray) = input.channel.read(ByteBuffer.wrap(buf), at)
        override fun close() { input.close(); fd.close(); temp?.delete() }
    }

    /** Our address inside Tailscale's 100.64.0.0/10 range. */
    private fun tailscaleAddress(): InetAddress? = runCatching {
        NetworkInterface.getNetworkInterfaces().asSequence().flatMap { it.inetAddresses.asSequence() }.firstOrNull {
            it is Inet4Address && it.address[0] == 100.toByte() && (it.address[1].toInt() and 0xC0) == 0x40
        }
    }.getOrNull()
}
