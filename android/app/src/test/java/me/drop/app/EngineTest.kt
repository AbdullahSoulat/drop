package me.drop.app

import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.*
import org.junit.Before
import org.junit.Test
import java.io.File
import java.io.IOException
import java.io.RandomAccessFile
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.nio.file.Files
import java.util.concurrent.ConcurrentHashMap
import javax.net.SocketFactory
import kotlin.random.Random

/** Runs the app's engine against the real hub binary, one loopback address per device. */
class EngineTest {
    private val dir = Files.createTempDirectory("drop").toFile()
    private lateinit var hub: Process
    private lateinit var url: String
    private val engines = ArrayList<Engine>()

    @Before fun up() {
        val bin = System.getProperty("drop.hub")!!
        check(bin.isNotEmpty()) { "set DROP_TEST_HUB" }
        val port = java.net.ServerSocket(0).use { it.localPort }
        url = "http://127.0.0.1:$port"
        hub = ProcessBuilder(bin, "127.0.0.1:$port", File(dir, "hub").path).redirectErrorStream(true).redirectOutput(File(dir, "log")).start()
        until { runCatching { Socket("127.0.0.1", port).close() }.isSuccess }
    }
    @After fun down() { engines.forEach { it.close() }; hub.destroy(); dir.deleteRecursively() }

    private fun until(f: () -> Boolean) {
        val end = System.nanoTime() + 20_000_000_000
        while (!f()) { if (System.nanoTime() > end) fail("timed out"); Thread.sleep(20) }
    }

    inner class Folder(name: String) : Platform {
        val root = File(dir, name).apply { mkdirs() }
        val arrivals: MutableSet<String> = ConcurrentHashMap.newKeySet()
        val done: MutableSet<String> = ConcurrentHashMap.newKeySet()
        @Volatile var s = Snapshot()
        var onWrite: (Long) -> Unit = {}
        override var sending = emptySet<String>()
        override fun sink(id: String, i: Int, name: String) = object : Sink {
            val f = RandomAccessFile(File(root, "$id-$i"), "rw")
            override val have = f.length()
            override fun write(at: Long, buf: ByteArray, n: Int) { onWrite(at); f.seek(at); f.write(buf, 0, n) }
            override fun close() = f.close()
        }
        override fun commit(t: Transfer) { done += t.id }
        override fun committed(id: String) = id in done
        override fun discard(id: String, files: Int) { for (i in 0 until files) File(root, "$id-$i").delete() }
        override fun arrived(t: Transfer) { assertTrue("arrived twice", arrivals.add(t.id)) }
        override fun changed(s: Snapshot) { this.s = s }
    }

    private class Bytes(override val name: String, val b: ByteArray) : Source {
        @Volatile var closed = false
        override val size = b.size.toLong()
        override fun read(at: Long, buf: ByteArray): Int {
            if (closed) throw IOException("closed")
            val n = minOf(buf.size, b.size - at.toInt()); System.arraycopy(b, at.toInt(), buf, 0, n); return n
        }
        override fun close() { closed = true }
    }

    private fun engine(ip: String, f: Folder, onlyHub: Boolean = false): Engine {
        val me = InetAddress.getByName(ip)
        val sockets = object : SocketFactory() {
            override fun createSocket() = object : Socket() {
                init { bind(InetSocketAddress(me, 0)) }
                override fun connect(a: java.net.SocketAddress, t: Int) {
                    if (onlyHub && (a as InetSocketAddress).address.hostAddress != "127.0.0.1") throw IOException("no route")
                    super.connect(a, t)
                }
            }
            override fun createSocket(h: String?, p: Int) = throw IOException()
            override fun createSocket(h: String?, p: Int, l: InetAddress?, lp: Int) = throw IOException()
            override fun createSocket(h: InetAddress?, p: Int) = throw IOException()
            override fun createSocket(h: InetAddress?, p: Int, l: InetAddress?, lp: Int) = throw IOException()
        }
        return Engine(url, f, { me }, OkHttpClient.Builder().socketFactory(sockets).build()).also { engines += it; it.start(); until { f.s.connected } }
    }

    private fun Folder.sees(id: String) = until { s.devices.any { it.id == id } }
    private val big = Random(1).nextBytes(20 shl 20)

    @Test fun directBothWays() {
        val fa = Folder("a"); val fb = Folder("b")
        val a = engine("127.0.0.2", fa); val b = engine("127.0.0.3", fb)
        fa.sees("B")
        val src = Bytes("x", big); val empty = Bytes("e", ByteArray(0))
        a.send("B", listOf(src, empty))
        until { fa.s.transfers.firstOrNull()?.state == "delivered" }
        val t = fa.s.transfers[0]
        assertFalse("should not have used the hub", t.relay)
        assertArrayEquals(big, File(fb.root, "${t.id}-0").readBytes())
        assertEquals(0, File(fb.root, "${t.id}-1").length())
        until { src.closed && empty.closed && !a.busy && !b.busy }
        b.sendText("A", "hi")
        until { fa.arrivals.size == 1 && fb.s.transfers.first { it.text == "hi" }.state == "delivered" }
    }

    @Test fun hubWhenDirectIsBlocked() {
        val fa = Folder("a"); val fb = Folder("b")
        val a = engine("127.0.0.2", fa); engine("127.0.0.3", fb, onlyHub = true)
        fa.sees("B")
        a.send("B", listOf(Bytes("x", big)))
        until { fa.s.transfers.firstOrNull()?.state == "delivered" }
        assertTrue(fa.s.transfers[0].relay)
        assertArrayEquals(big, File(fb.root, "${fa.s.transfers[0].id}-0").readBytes())
    }

    @Test fun receiverRestartsAndResumes() {
        val fa = Folder("a"); val fb = Folder("b")
        val a = engine("127.0.0.2", fa)
        val first = engine("127.0.0.3", fb)
        fa.sees("B")
        val starts = ArrayList<Long>()
        fb.onWrite = { if (it > 4 shl 20) { first.close(); throw IOException("process died") } }
        // A dying process reports nothing, so stand in for that with a fresh platform below.
        val src = Bytes("x", big)
        val half = File(fb.root, "seed").apply { writeBytes(big.copyOf(5 shl 20)) }
        first.close()
        until { fa.s.devices.any { it.id == "B" && !it.online } }
        a.send("B", listOf(src))
        until { fa.s.transfers.firstOrNull()?.state == "stored" }
        until { src.closed }
        half.renameTo(File(fb.root, "${fa.s.transfers[0].id}-0"))
        fb.onWrite = { synchronized(starts) { starts += it } }
        engine("127.0.0.3", fb)
        until { fa.s.transfers[0].state == "delivered" }
        assertEquals(5L shl 20, starts.first())
        assertArrayEquals(big, File(fb.root, "${fa.s.transfers[0].id}-0").readBytes())
    }

    @Test fun cancelStopsAndCleansUp() {
        val fa = Folder("a"); val fb = Folder("b")
        val a = engine("127.0.0.2", fa); val b = engine("127.0.0.3", fb)
        fa.sees("B")
        fb.onWrite = { Thread.sleep(50) }
        val src = Bytes("x", big)
        a.send("B", listOf(src))
        until { fa.s.transfers[0].state == "receiving" }
        a.cancel(fa.s.transfers[0].id)
        until { !b.busy && !a.busy && src.closed }
        until { fb.root.list()!!.isEmpty() }
        assertTrue(fb.arrivals.isEmpty())
        assertEquals("cancelled", fb.s.transfers[0].state)
    }

    @Test fun deadSenderIsReported() {
        val fa = Folder("a"); val fb = Folder("b")
        val first = engine("127.0.0.3", fb); first.close()
        val a = engine("127.0.0.2", fa)
        until { fa.s.devices.any { it.id == "B" && !it.online } }
        a.sendText("B", "queued")
        a.send("B", listOf(object : Source {
            override val name = "slow"; override val size = 10L shl 20
            override fun read(at: Long, buf: ByteArray): Int { Thread.sleep(300); return buf.size }
            override fun close() {}
        }))
        until { fa.s.transfers.any { it.state == "uploading" } }
        val kept = fa.sending
        assertEquals(1, kept.size)
        a.close()
        val again = Folder("a").apply { sending = kept }
        engine("127.0.0.2", again)
        until { again.s.transfers.first { it.id in kept }.state == "failed" }
        assertEquals("stored", again.s.transfers.first { it.text == "queued" }.state)
    }
}
