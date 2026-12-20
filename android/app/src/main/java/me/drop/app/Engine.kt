package me.drop.app

import okhttp3.Call
import okhttp3.MediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import okio.BufferedSink
import org.json.JSONArray
import org.json.JSONObject
import java.io.Closeable
import java.io.IOException
import java.net.InetAddress
import java.net.Proxy
import java.security.SecureRandom
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicLong

/** A file to send. [read] fills [buf] from [at] and may be called from several threads. */
interface Source : Closeable {
    val name: String
    val size: Long
    fun read(at: Long, buf: ByteArray): Int
}

/** Where an incoming file is being written. */
interface Sink : Closeable {
    val have: Long
    fun write(at: Long, buf: ByteArray, n: Int)
}

/** What the engine needs from the phone; a plain folder stands in during tests. */
interface Platform {
    fun sink(id: String, i: Int, name: String): Sink
    fun commit(t: Transfer)
    fun committed(id: String): Boolean
    fun discard(id: String, files: Int)
    fun arrived(t: Transfer)
    fun changed(s: Snapshot)
    var sending: Set<String>
}

class HubError(val code: Int, message: String) : IOException(message) {
    val permanent get() = code in 400..499 && code != 400 && code != 416
}
private class DiskError(e: Exception) : IOException(e)

private class Job {
    @Volatile var stopped = false
    @Volatile private var call: Call? = null
    fun run(c: Call): Response {
        call = c
        if (stopped) throw IOException("stopped")
        return c.execute()
    }
    fun stop() { stopped = true; call?.cancel() }
    fun sleep(ms: Long) {
        val end = System.nanoTime() + ms * 1_000_000
        while (!stopped && System.nanoTime() < end) Thread.sleep(50)
        if (stopped) throw IOException("stopped")
    }
}

class Engine(
    private val hub: String,
    private val platform: Platform,
    private val localAddress: () -> InetAddress?,
    base: OkHttpClient = OkHttpClient(),
) {
    private val http = base.newBuilder().proxy(Proxy.NO_PROXY)
        .connectTimeout(5, TimeUnit.SECONDS).readTimeout(60, TimeUnit.SECONDS).writeTimeout(60, TimeUnit.SECONDS).build()
    private val quick = http.newBuilder().callTimeout(20, TimeUnit.SECONDS).build()
    private val direct = http.newBuilder().readTimeout(10, TimeUnit.SECONDS).build()
    private val stream = http.newBuilder().readTimeout(5, TimeUnit.MINUTES).build()
    private val pool = Executors.newCachedThreadPool { Thread(it, "drop").apply { isDaemon = true } }

    private class Outgoing(val files: List<Source>, val server: DirectServer?) {
        var upload: Job? = null
        fun close() { upload?.stop(); server?.close(); files.forEach { runCatching { it.close() } } }
    }

    private val lock = Any()
    private var snap = Snapshot()
    private val outgoing = HashMap<String, Outgoing>()
    private val incoming = HashMap<String, Job>()
    private val acked = ConcurrentHashMap.newKeySet<String>()
    private var lost = platform.sending // sends cut short when the app last died
    private var watcher: Thread? = null
    @Volatile private var events: Call? = null
    @Volatile private var closed = false

    val busy get() = synchronized(lock) { outgoing.isNotEmpty() || incoming.isNotEmpty() }

    private fun publish() { if (!closed) platform.changed(snap) }

    private fun update(f: (Snapshot) -> Snapshot) = synchronized(lock) {
        snap = f(snap)
        publish()
    }

    // --- hub connection ---

    fun start() = synchronized(lock) {
        if (watcher == null) watcher = Thread({ watch() }, "drop-events").apply { isDaemon = true; start() }
    }

    /** Reconnect now, because the network changed or the user is looking. */
    fun kick(force: Boolean) {
        if (force || !snap.connected) {
            events?.cancel()
            watcher?.interrupt()
        }
    }

    fun close() {
        closed = true
        kick(true)
        synchronized(lock) {
            outgoing.values.forEach { it.close() }
            incoming.values.forEach { it.stop() }
        }
    }

    private fun watch() {
        var wait = 1000L
        while (!closed) {
            var problem = "Can't reach your VPS. Is Tailscale on?"
            try {
                val call = stream.newCall(Request.Builder().url("$hub/api/events?kind=app").build())
                events = call
                call.execute().use { res ->
                    check(res)
                    val src = res.body!!.source()
                    var ev = ""
                    while (true) {
                        val line = src.readUtf8Line() ?: break
                        if (line.startsWith("event: ")) ev = line.substring(7)
                        else if (line.startsWith("data: ")) { on(ev, line.substring(6)); wait = 1000 }
                    }
                }
            } catch (e: HubError) {
                problem = e.message ?: problem
            } catch (_: IOException) {
            } catch (_: IllegalArgumentException) {
                problem = "The VPS address is not valid"
            }
            if (closed) return
            update { it.copy(connected = false, problem = problem) }
            wait = try { Thread.sleep(wait); minOf(wait * 2, 60_000) } catch (_: InterruptedException) { 1000 }
        }
    }

    private fun on(ev: String, data: String) {
        when (ev) {
            "state" -> {
                val j = JSONObject(data)
                val ts = j.getJSONArray("transfers").map(::transfer)
                update { Snapshot(true, null, j.getJSONArray("devices").map(::device), ts, j.optInt("app")) }
                val gone = synchronized(lock) { lost.also { lost = emptySet() } - outgoing.keys }
                ts.filter { it.id in gone && !it.over && !it.onHub }.forEach { cancel(it.id, "Drop was closed while sending") }
                if (gone.isNotEmpty()) synchronized(lock) { platform.sending = outgoing.keys.toSet() }
                ts.forEach(::see)
            }
            "devices" -> { val d = JSONArray(data).map(::device); update { it.copy(devices = d) } }
            "transfer" -> { val t = transfer(JSONObject(data)); put(t); see(t) }
        }
    }

    private fun put(t: Transfer) = update { s ->
        s.copy(transfers = (s.transfers.filter { it.id != t.id } + t).sortedByDescending { it.created })
    }

    private fun check(res: Response) {
        if (res.code !in 200..206) throw HubError(res.code, res.peekBody(500).string().trim())
    }

    private fun post(path: String, body: JSONObject = JSONObject(), method: String = "POST"): String =
        quick.newCall(Request.Builder().url(hub + path).header("X-Drop", "1").method(method, body.toString().toRequestBody()).build())
            .execute().use { check(it); it.body!!.string() }

    private fun see(t: Transfer) {
        val me = synchronized(lock) { snap.me?.id } ?: return
        if (t.from == me) feed(t) else if (t.to == me) take(t)
    }

    // --- user actions; blocking ones throw IOException ---

    fun rename(name: String) { post("/api/me", JSONObject().put("name", name)) }

    fun clear(id: String) {
        post("/api/transfers/$id", method = "DELETE")
        update { s -> s.copy(transfers = s.transfers.filter { it.id != id }) }
    }

    fun cancel(id: String, error: String = "") {
        pool.execute { runCatching { post("/api/transfers/$id/cancel", JSONObject().put("error", error)) } }
    }

    fun sendText(to: String, text: String) {
        put(transfer(JSONObject(post("/api/transfers", JSONObject().put("to", to).put("text", text)))))
    }

    /** Takes ownership of [files] and closes them when the transfer ends. */
    fun send(to: String, files: List<Source>) {
        val server = localAddress()?.let { a -> runCatching { DirectServer(a, files, pool) }.getOrNull() }
        val out = Outgoing(files, server)
        try {
            val body = JSONObject().put("to", to).put("files", JSONArray(files.map { JSONObject().put("name", it.name).put("size", it.size) }))
            if (server != null) body.put("port", server.port).put("token", server.token)
            val t = transfer(JSONObject(post("/api/transfers", body)))
            synchronized(lock) {
                outgoing[t.id] = out
                platform.sending = outgoing.keys.toSet()
            }
            // An event may have overtaken this reply, so act on the newest view.
            val now = synchronized(lock) { snap.transfers.firstOrNull { it.id == t.id } ?: t }
            put(now)
            feed(now)
        } catch (e: Exception) {
            out.close()
            throw e
        }
    }

    // --- sending ---

    private fun feed(t: Transfer): Unit = synchronized(lock) {
        val out = outgoing[t.id] ?: return
        if (t.over || t.onHub) { // once the hub has it all, our copy is no longer needed
            if (t.over || t.relay) {
                outgoing.remove(t.id)
                platform.sending = outgoing.keys.toSet()
                out.close()
                publish()
            }
        } else if (t.relay && out.upload == null) {
            val job = Job().also { out.upload = it }
            pool.execute {
                try {
                    out.files.forEachIndexed { i, f -> upload(job, t.id, i, f, t.files[i].hub) }
                } catch (e: IOException) {
                    if (!job.stopped) cancel(t.id, if (e is HubError) e.message!! else "Could not read the file")
                }
            }
        }
    }

    private class ReadError(e: Exception?) : IOException(e)

    private fun upload(job: Job, id: String, i: Int, f: Source, from: Long) {
        var have = from
        var wait = 1000L
        while (have < f.size) {
            val start = have
            try {
                val body = object : RequestBody() {
                    override fun contentType(): MediaType? = null
                    override fun contentLength() = f.size - start
                    override fun isOneShot() = true
                    override fun writeTo(sink: BufferedSink) = copy(f, start) { b, n -> sink.write(b, 0, n) }
                }
                val req = Request.Builder().url("$hub/api/transfers/$id/files/$i?offset=$start").header("X-Drop", "1").put(body).build()
                job.run(http.newCall(req)).use { res ->
                    if (res.code == 200) return
                    res.header("X-Have")?.toLongOrNull()?.let { if (it != have) { have = it; wait = 0 } }
                    check(res)
                }
            } catch (e: ReadError) {
                throw e
            } catch (e: HubError) {
                if (e.permanent || e.code == 507) throw e
            } catch (_: IOException) {
            }
            job.sleep(wait)
            wait = minOf(maxOf(wait * 2, 1000), 20_000)
        }
    }

    // --- receiving ---

    private fun take(t: Transfer): Unit = synchronized(lock) {
        val job = incoming[t.id]
        if (t.over) {
            if (t.state != "delivered") job?.stop()
            return
        }
        if (job != null || t.id in acked) return
        val mine = Job().also { incoming[t.id] = it }
        pool.execute {
            try {
                receive(mine, t)
            } catch (e: IOException) {
                if (e is DiskError) cancel(t.id, "The receiver could not save the file")
                val cancelled = synchronized(lock) { snap.transfers.firstOrNull { it.id == t.id }?.let { it.over && it.state != "delivered" } ?: false }
                if (cancelled || e is DiskError || e is HubError) platform.discard(t.id, t.files.size)
            } finally {
                synchronized(lock) { incoming.remove(t.id); publish() }
            }
        }
    }

    private fun receive(job: Job, t: Transfer) {
        var route = t.direct
        if (!platform.committed(t.id)) {
            t.files.forEachIndexed { i, f ->
                val sink = try { platform.sink(t.id, i, f.name) } catch (e: Exception) { throw DiskError(e) }
                sink.use { route = fetch(job, t, i, route, it) }
            }
            try { platform.commit(t) } catch (e: Exception) { throw DiskError(e) }
            platform.arrived(t)
        }
        acked += t.id
        val done = JSONObject().put("via", if (route.isEmpty()) "hub" else "direct")
        var wait = 1000L
        while (true) {
            try { post("/api/transfers/${t.id}/done", done); return } catch (e: IOException) { if (e is HubError && e.permanent) return }
            job.sleep(wait)
            wait = minOf(wait * 2, 30_000)
        }
    }

    /** Returns the direct URL, or "" once that route has been given up on. */
    private fun fetch(job: Job, t: Transfer, i: Int, from: String, sink: Sink): String {
        var route = from
        val size = t.files[i].size
        val at = AtomicLong(sink.have.let { if (it > size) 0 else it })
        var fails = 0
        var wait = 1000L
        while (at.get() < size) {
            val before = at.get()
            try {
                if (route.isEmpty()) post("/api/transfers/${t.id}/relay")
                pull(job, t, i, route, sink, at, size)
                continue
            } catch (e: DiskError) {
                throw e
            } catch (e: IOException) {
                if (job.stopped || (route.isEmpty() && e is HubError && e.permanent)) throw e
            }
            if (at.get() > before) { fails = 0; wait = 1000 }
            fails++
            if (route.isNotEmpty() && fails >= 2) { route = ""; wait = 0 }
            job.sleep(wait)
            wait = minOf(maxOf(wait * 2, 1000), 20_000)
        }
        return route
    }

    private fun pull(job: Job, t: Transfer, i: Int, route: String, sink: Sink, at: AtomicLong, size: Long) {
        val start = at.get()
        val url = if (route.isEmpty()) "$hub/api/transfers/${t.id}/files/$i" else route + i
        val req = Request.Builder().url(url).header("Accept-Encoding", "identity")
        if (start > 0) req.header("Range", "bytes=$start-")
        job.run((if (route.isEmpty()) http else direct).newCall(req.build())).use { res ->
            check(res)
            if (res.code != (if (start > 0) 206 else 200) || res.body!!.contentLength() != size - start) throw IOException("the file changed")
            val input = res.body!!.byteStream()
            val buf = ByteArray(128 shl 10)
            val reporting = java.util.concurrent.atomic.AtomicBoolean()
            var last = 0L
            while (at.get() < size) {
                val n = input.read(buf, 0, minOf(buf.size.toLong(), size - at.get()).toInt())
                if (n < 0) throw IOException("cut short")
                try { sink.write(at.get(), buf, n) } catch (e: Exception) { throw DiskError(e) }
                val now = at.addAndGet(n.toLong())
                if (System.nanoTime() - last > 400_000_000 && reporting.compareAndSet(false, true)) {
                    last = System.nanoTime()
                    val p = JSONObject().put("file", i).put("bytes", now).put("via", if (route.isEmpty()) "hub" else "direct")
                    pool.execute { runCatching { post("/api/transfers/${t.id}/progress", p) }; reporting.set(false) }
                }
            }
        }
    }

    companion object {
        internal fun copy(f: Source, from: Long, out: (ByteArray, Int) -> Unit) {
            val buf = ByteArray(128 shl 10)
            var at = from
            while (at < f.size) {
                val n = try { f.read(at, buf) } catch (e: Exception) { throw ReadError(e) }
                if (n <= 0) throw ReadError(null)
                val k = minOf(n.toLong(), f.size - at).toInt()
                out(buf, k)
                at += k
            }
        }

        internal fun token() = ByteArray(16).also { SecureRandom().nextBytes(it) }.joinToString("") { "%02x".format(it) }
    }
}
