package me.drop.app

import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import org.json.JSONArray
import org.json.JSONObject

data class FileInfo(val name: String, val size: Long, val hub: Long = 0, val got: Long = 0)

data class Transfer(
    val id: String, val from: String, val fromName: String, val to: String, val toName: String,
    val created: Long, val finished: Long, val text: String, val files: List<FileInfo>,
    val state: String, val relay: Boolean, val direct: String, val error: String,
) {
    val over get() = state == "delivered" || state == "cancelled" || state == "failed"
    val onHub get() = files.all { it.hub >= it.size }
    val total get() = files.sumOf { it.size }
    val moved get() = files.sumOf { it.got }.let { if (it > 0) it else files.sumOf { f -> f.hub } }
    val title get() = when {
        text.isNotEmpty() -> text
        files.size == 1 -> files[0].name
        else -> "${files[0].name} and ${files.size - 1} more"
    }
}

data class Device(val id: String, val name: String, val online: Boolean, val self: Boolean)

data class Snapshot(
    val connected: Boolean = false,
    val problem: String? = null,
    val devices: List<Device> = emptyList(),
    val transfers: List<Transfer> = emptyList(),
    val appVersion: Int = 0,
) {
    val me get() = devices.firstOrNull { it.self }
    val others get() = devices.filter { !it.self }
}

fun <T> JSONArray.map(f: (JSONObject) -> T): List<T> = (0 until length()).map { f(getJSONObject(it)) }

fun device(j: JSONObject) = Device(j.getString("id"), j.getString("name"), j.getBoolean("online"), j.getBoolean("self"))

fun transfer(j: JSONObject) = Transfer(
    j.getString("id"), j.getString("from"), j.getString("fromName"), j.getString("to"), j.getString("toName"),
    j.getLong("created"), j.optLong("finished"), j.optString("text"),
    j.getJSONArray("files").map { FileInfo(it.getString("name"), it.getLong("size"), it.getLong("hub"), it.getLong("got")) },
    j.getString("state"), j.getBoolean("relay"), j.optString("direct"), j.optString("error"),
)

fun size(n: Long): String {
    var v = n.toDouble()
    var i = 0
    while (v >= 1000 && i < 4) { v /= 1000; i++ }
    val s = if (i > 0 && v < 10) "%.1f".format(v) else "%.0f".format(v)
    return s + " " + listOf("B", "KB", "MB", "GB", "TB")[i]
}

fun timeLeft(s: Double) = when {
    s < 60 -> "${s.toInt() + 1} s left"
    s < 3600 -> "${(s / 60).toInt() + 1} min left"
    else -> "%.1f h left".format(s / 3600)
}

/** Turns what someone types for their server into a base URL, or null if it cannot be one. */
fun hubAddress(typed: String): String? {
    val s = typed.trim()
    val url = (if ("://" in s) s else "http://$s").toHttpUrlOrNull() ?: return null
    val named = Regex("://[^/]*:\\d+(/|$)").containsMatchIn(if ("://" in s) s else "http://$s")
    val port = if (named || url.isHttps) url.port else 8484
    return url.newBuilder().username("").password("").port(port).encodedPath("/").query(null).fragment(null).build().toString().trimEnd('/')
}
