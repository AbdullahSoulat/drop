package me.drop.app

import java.io.Closeable
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.util.Collections
import java.util.concurrent.Executor

/** Just enough HTTP to hand files to another device, under a secret path. */
class DirectServer(address: InetAddress, private val files: List<Source>, private val pool: Executor) : Closeable {
    val token = Engine.token()
    private val server = ServerSocket(0, 16, address)
    val port get() = server.localPort
    private val open = Collections.synchronizedSet(HashSet<Socket>())

    init {
        pool.execute {
            while (!server.isClosed) {
                val s = try { server.accept() } catch (_: Exception) { break }
                open += s
                pool.execute {
                    try { s.use(::serve) } catch (_: Exception) { } finally { open -= s }
                }
            }
        }
    }

    private fun serve(s: Socket) {
        s.soTimeout = 30_000
        val input = s.getInputStream().buffered()
        val head = StringBuilder()
        while (!head.endsWith("\r\n\r\n")) {
            val b = input.read()
            if (b < 0 || head.length > 16_384) return
            head.append(b.toChar())
        }
        val lines = head.lines()
        val (method, path) = lines[0].split(" ")
        val out = s.getOutputStream()
        val f = path.takeIf { method == "GET" && it.startsWith("/$token/") }?.substringAfterLast("/")?.toIntOrNull()?.let(files::getOrNull)
        if (f == null) {
            out.write("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".toByteArray())
            return
        }
        val range = lines.firstOrNull { it.startsWith("range:", true) }?.substringAfter("bytes=", "")?.substringBefore("-")?.trim()?.toLongOrNull()
        val from = range ?: 0
        if (from < 0 || (from >= f.size && from > 0)) {
            out.write("HTTP/1.1 416 Range Not Satisfiable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".toByteArray())
            return
        }
        val status = if (range == null) "200 OK" else "206 Partial Content\r\nContent-Range: bytes $from-${f.size - 1}/${f.size}"
        out.write("HTTP/1.1 $status\r\nContent-Type: application/octet-stream\r\nContent-Length: ${f.size - from}\r\nConnection: close\r\n\r\n".toByteArray())
        Engine.copy(f, from) { b, n -> out.write(b, 0, n) }
        out.flush()
        s.shutdownOutput()
        while (input.read() >= 0) Unit // let the receiver close first, so no data is lost
    }

    override fun close() {
        server.close()
        synchronized(open) { open.toList() }.forEach { runCatching { it.close() } }
    }
}
