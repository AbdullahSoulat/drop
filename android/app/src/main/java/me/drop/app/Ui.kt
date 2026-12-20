package me.drop.app

import android.os.Build
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import java.text.DateFormat
import java.util.Date

@Composable
fun DropTheme(content: @Composable () -> Unit) {
    val dark = isSystemInDarkTheme()
    val c = LocalContext.current
    val colors = when {
        Build.VERSION.SDK_INT >= 31 -> if (dark) dynamicDarkColorScheme(c) else dynamicLightColorScheme(c)
        dark -> darkColorScheme(primary = Color(0xFF5FD0BA), onPrimary = Color(0xFF06231D))
        else -> lightColorScheme(primary = Color(0xFF0B6E5F))
    }
    MaterialTheme(colors, content = content)
}

class Card(val text: String, val button: String, val onClick: () -> Unit)

class Actions(
    val device: (Device) -> Unit = {}, val rename: () -> Unit = {}, val cancel: (Transfer) -> Unit = {}, val clear: (Transfer) -> Unit = {},
    val open: (Transfer) -> Unit = {}, val copy: (Transfer) -> Unit = {}, val server: () -> Unit = {},
)

@Composable
fun Home(s: Snapshot, cards: List<Card>, canOpen: (Transfer) -> Boolean, act: Actions) {
    Surface(Modifier.fillMaxSize()) {
        Box(Modifier.fillMaxSize().safeDrawingPadding(), Alignment.TopCenter) {
            LazyColumn(Modifier.widthIn(max = 640.dp).fillMaxSize(), contentPadding = PaddingValues(horizontal = 16.dp, vertical = 12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                item {
                    Row(Modifier.fillMaxWidth().padding(bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                        Text("Drop", style = MaterialTheme.typography.headlineLarge, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                        s.me?.let { TextButton(act.rename) { Text(it.name) } }
                    }
                }
                if (!s.connected) item {
                    Column {
                        Text(s.problem ?: "Connecting…", color = if (s.problem != null) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant)
                        if (s.problem != null) TextButton(act.server, contentPadding = PaddingValues(vertical = 8.dp)) { Text("Change server address") }
                    }
                }
                items(cards) { c ->
                    Surface(color = MaterialTheme.colorScheme.secondaryContainer, shape = MaterialTheme.shapes.large) {
                        Row(Modifier.fillMaxWidth().padding(start = 16.dp, end = 8.dp, top = 8.dp, bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                            Text(c.text, Modifier.weight(1f)); TextButton(c.onClick, colors = ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.onSecondaryContainer)) { Text(c.button, fontWeight = FontWeight.Bold) }
                        }
                    }
                }
                if (s.connected && s.others.isEmpty()) item { Text("Open Drop on another device and it shows up here.", color = MaterialTheme.colorScheme.onSurfaceVariant) }
                items(s.others, key = { it.id }) { DeviceRow(it) { act.device(it) } }
                if (s.transfers.isNotEmpty()) item { Text("Transfers", Modifier.padding(top = 20.dp), style = MaterialTheme.typography.titleSmall, color = MaterialTheme.colorScheme.onSurfaceVariant) }
                items(s.transfers, key = { it.id }) { TransferRow(it, it.from == s.me?.id, canOpen(it), act) }
            }
        }
    }
}

@Composable
fun DeviceRow(d: Device, onClick: () -> Unit) {
    val c = MaterialTheme.colorScheme
    Surface(onClick, color = c.surfaceContainerHigh, shape = MaterialTheme.shapes.large) {
        Row(Modifier.fillMaxWidth().padding(16.dp), verticalAlignment = Alignment.CenterVertically) {
            Box(Modifier.size(10.dp).clip(CircleShape).background(if (d.online) c.primary else c.outlineVariant))
            Column(Modifier.padding(start = 14.dp)) {
                Text(d.name, style = MaterialTheme.typography.titleMedium)
                Text(if (d.online) "Online" else "Offline, gets it later", style = MaterialTheme.typography.bodyMedium, color = c.onSurfaceVariant)
            }
        }
    }
}

@Composable
private fun speedOf(t: Transfer): Double {
    class Rate { var n = 0L; var at = 0L; var v = 0.0 }
    val r = remember(t.id) { Rate() }
    val now = System.nanoTime()
    val dt = (now - r.at) / 1e9
    if (r.at == 0L || t.moved < r.n) { r.n = t.moved; r.at = now; r.v = 0.0 }
    else if (dt > 0.7) { val v = (t.moved - r.n) / dt; r.v = if (r.v > 0) r.v * .6 + v * .4 else v; r.n = t.moved; r.at = now }
    return r.v
}

@Composable
fun TransferRow(t: Transfer, mine: Boolean, canOpen: Boolean, act: Actions) {
    val c = MaterialTheme.colorScheme
    val who = if (mine) t.toName else t.fromName
    var line = when (t.state) {
        "waiting" -> if (mine) "Starting, to $who" else "Starting, from $who"
        "uploading" -> if (mine) "Uploading to the VPS for $who" else "Coming from $who"
        "receiving" -> if (mine) "$who is receiving" else "Receiving from $who"
        "stored" -> if (!mine) "From $who" else if (t.text.isEmpty()) "Uploaded. Waiting for $who" else "Waiting for $who"
        "delivered" -> if (mine) "✓ Delivered to $who" else "✓ Received from $who"
        "cancelled" -> if (mine) "Cancelled, to $who" else "Cancelled, from $who"
        else -> t.error.ifEmpty { "Failed" }
    }
    if (t.total > 0) line += " · ${size(t.total)}"
    val v = speedOf(t)
    if ((t.state == "uploading" || t.state == "receiving") && v > 1) line += " · ${size(v.toLong())}/s · ${timeLeft((t.total - t.moved) / v)}"
    if (t.over) line += " · " + remember(t.finished) { DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT).format(Date(t.finished)) }
    Surface(color = c.surfaceContainerLow, shape = MaterialTheme.shapes.large) {
        Column(Modifier.fillMaxWidth().padding(start = 16.dp, top = 12.dp, end = 8.dp, bottom = 4.dp)) {
            Text(t.title, style = MaterialTheme.typography.titleSmall, maxLines = 3, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(end = 8.dp))
            Text(line, style = MaterialTheme.typography.bodyMedium, color = when (t.state) { "delivered" -> c.primary; "failed" -> c.error; else -> c.onSurfaceVariant }, modifier = Modifier.padding(end = 8.dp))
            if (!t.over && t.total > 0 && t.state != "stored") LinearProgressIndicator({ t.moved.toFloat() / t.total }, Modifier.fillMaxWidth().padding(top = 10.dp, end = 8.dp))
            Row(Modifier.align(Alignment.End)) {
                if (t.text.isNotEmpty()) TextButton({ act.copy(t) }) { Text("Copy") }
                if (canOpen) TextButton({ act.open(t) }) { Text("Open") }
                if (t.over) TextButton({ act.clear(t) }) { Text("Clear") } else TextButton({ act.cancel(t) }) { Text("Cancel") }
            }
        }
    }
}

/** First launch: which server to use. [save] returns false for something that is not an address. */
@Composable
fun Setup(current: String, save: (String) -> Boolean) {
    var typed by remember { mutableStateOf(current) }
    var wrong by remember { mutableStateOf(false) }
    Surface(Modifier.fillMaxSize()) {
        Box(Modifier.fillMaxSize().safeDrawingPadding(), Alignment.TopCenter) {
            Column(Modifier.widthIn(max = 640.dp).fillMaxWidth().padding(16.dp), verticalArrangement = Arrangement.spacedBy(16.dp)) {
                Text("Drop", style = MaterialTheme.typography.headlineLarge, fontWeight = FontWeight.SemiBold)
                Text("Enter the Tailscale address of the server where you run the Drop hub.")
                OutlinedTextField(typed, { typed = it; wrong = false }, Modifier.fillMaxWidth(), label = { Text("Server address") }, singleLine = true, isError = wrong,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, autoCorrectEnabled = false),
                    supportingText = { Text(if (wrong) "That is not a valid address" else "For example my-server or 100.64.0.1") })
                Button({ wrong = !save(typed) }, Modifier.align(Alignment.End), enabled = typed.isNotBlank()) { Text("Connect") }
            }
        }
    }
}

/** What to send, once a device is chosen. */
@Composable
fun ComposeSheet(d: Device, photos: () -> Unit, files: () -> Unit, text: (String) -> Unit) {
    var s by remember { mutableStateOf("") }
    Column(Modifier.fillMaxWidth().padding(horizontal = 20.dp).padding(bottom = 24.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text("Send to ${d.name}", style = MaterialTheme.typography.titleLarge)
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Button(photos, Modifier.weight(1f)) { Text("Photos") }
            Button(files, Modifier.weight(1f)) { Text("Files") }
        }
        OutlinedTextField(s, { s = it }, Modifier.fillMaxWidth(), label = { Text("Text or link") }, maxLines = 6)
        TextButton({ text(s.trim()) }, Modifier.align(Alignment.End), enabled = s.isNotBlank()) { Text("Send text") }
    }
}

/** Shown from Android's share sheet. Several devices can be ticked. */
@Composable
fun ShareSheet(what: String, s: Snapshot, busy: Boolean, send: (Set<String>) -> Unit) {
    var picked by remember { mutableStateOf(setOf<String>()) }
    Column(Modifier.fillMaxWidth().padding(horizontal = 20.dp).padding(bottom = 24.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
        Text("Send $what to", style = MaterialTheme.typography.titleLarge, maxLines = 2, overflow = TextOverflow.Ellipsis)
        if (!s.connected) Text(s.problem ?: "Connecting…", color = MaterialTheme.colorScheme.onSurfaceVariant)
        else if (s.others.isEmpty()) Text("No other devices have Drop yet.", color = MaterialTheme.colorScheme.onSurfaceVariant)
        s.others.forEach { d ->
            Row(Modifier.fillMaxWidth().clip(MaterialTheme.shapes.large).clickable(enabled = !busy) { picked = if (d.id in picked) picked - d.id else picked + d.id }.padding(vertical = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                Checkbox(d.id in picked, null, Modifier.padding(12.dp))
                Column {
                    Text(d.name, style = MaterialTheme.typography.titleMedium)
                    Text(if (d.online) "Online" else "Offline, gets it later", style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
            }
        }
        Button({ send(picked) }, Modifier.fillMaxWidth(), enabled = !busy && s.connected && picked.isNotEmpty()) { Text(if (busy) "Preparing…" else "Send") }
    }
}
