package me.drop.app

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.BroadcastReceiver
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.net.Uri
import android.os.Build
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat

/** Keeps the process and its hub connection alive, and shows progress. */
class DropService : Service() {
    private lateinit var wake: PowerManager.WakeLock
    private var shown = ""

    override fun onBind(intent: Intent?) = null

    override fun onCreate() {
        super.onCreate()
        Notes.channels(this)
        ServiceCompat.startForeground(this, 1, note(phone.state), if (Build.VERSION.SDK_INT >= 34) ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE else 0)
        wake = getSystemService(PowerManager::class.java).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "drop:transfer").apply { setReferenceCounted(false) }
        phone.onChange = ::show
        show(phone.state)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == "copy") {
            getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText("Drop", intent.getStringExtra("text")))
            NotificationManagerCompat.from(this).cancel(intent.getStringExtra("id"), 2)
        }
        return START_STICKY
    }

    override fun onDestroy() {
        phone.onChange = null
        if (wake.isHeld) wake.release()
        super.onDestroy()
    }

    private fun show(s: Snapshot) {
        if (phone.engine.busy) wake.acquire(10 * 60_000) else if (wake.isHeld) wake.release()
        val n = note(s)
        val key = "${n.extras.getCharSequence(Notification.EXTRA_TITLE)}|${n.extras.getCharSequence(Notification.EXTRA_TEXT)}|${n.extras.getInt(Notification.EXTRA_PROGRESS)}"
        if (key == shown) return
        shown = key
        if (Notes.allowed(this)) NotificationManagerCompat.from(this).notify(1, n)
    }

    private fun note(s: Snapshot): Notification {
        val b = NotificationCompat.Builder(this, "running").setSmallIcon(R.drawable.ic_note).setOngoing(true).setSilent(true)
            .setContentIntent(Notes.openApp(this)).setColor(getColor(R.color.brand))
        val t = s.transfers.firstOrNull { !it.over && (it.state == "uploading" || it.state == "receiving") }
        if (t == null || t.total == 0L) return b.setContentTitle(if (s.connected) "Ready to receive" else "Not connected").setContentText(s.problem).build()
        val mine = t.from == s.me?.id
        val pct = (t.moved * 100 / t.total).toInt()
        return b.setContentTitle(if (mine) "Sending to ${t.toName}" else "Receiving from ${t.fromName}")
            .setContentText("$pct% of ${t.title}").setProgress(100, pct, false).build()
    }

    companion object {
        fun start(c: Context) {
            if (c.phone.hub.isEmpty()) return
            runCatching { ContextCompat.startForegroundService(c, Intent(c, DropService::class.java)) }
        }
    }
}

class StartReceiver : BroadcastReceiver() {
    override fun onReceive(c: Context, i: Intent) = DropService.start(c)
}

object Notes {
    fun channels(c: Context) = NotificationManagerCompat.from(c).createNotificationChannels(listOf(
        NotificationChannel("running", "Connection and progress", NotificationManager.IMPORTANCE_LOW),
        NotificationChannel("arrived", "Received", NotificationManager.IMPORTANCE_HIGH),
    ))

    fun allowed(c: Context) = Build.VERSION.SDK_INT < 33 ||
        ContextCompat.checkSelfPermission(c, Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED

    private const val FLAGS = PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT

    fun openApp(c: Context): PendingIntent = PendingIntent.getActivity(c, 0, Intent(c, MainActivity::class.java), FLAGS)

    fun view(uri: Uri, mime: String?): Intent = Intent(Intent.ACTION_VIEW).setDataAndType(uri, mime).addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_ACTIVITY_NEW_TASK)

    fun isLink(s: String) = Regex("https?://\\S+").matches(s)

    fun arrived(c: Context, t: Transfer, file: Uri?) {
        if (!allowed(c)) return
        channels(c)
        val n = t.id.hashCode()
        val b = NotificationCompat.Builder(c, "arrived").setSmallIcon(R.drawable.ic_note).setAutoCancel(true).setColor(c.getColor(R.color.brand))
            .setContentTitle("From ${t.fromName}").setContentText(t.title).setContentIntent(openApp(c))
        if (t.text.isNotEmpty()) {
            b.setStyle(NotificationCompat.BigTextStyle().bigText(t.text.take(2000)))
            // Very long text would not fit through the system; copy it in the app.
            if (t.text.length < 50_000) b.addAction(0, "Copy", PendingIntent.getService(c, n,
                Intent(c, DropService::class.java).setAction("copy").putExtra("text", t.text).putExtra("id", t.id), FLAGS))
            if (isLink(t.text)) b.addAction(0, "Open", PendingIntent.getActivity(c, n, Intent(Intent.ACTION_VIEW, Uri.parse(t.text)), FLAGS))
        } else if (t.files.size == 1 && file != null) {
            b.setContentIntent(PendingIntent.getActivity(c, n, view(file, c.contentResolver.getType(file)), FLAGS))
        }
        NotificationManagerCompat.from(c).notify(t.id, 2, b.build())
    }
}
