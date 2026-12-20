package me.drop.app

import android.graphics.Bitmap
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.asAndroidBitmap
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createComposeRule
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import java.io.File

@RunWith(RobolectricTestRunner::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
@Config(sdk = [35], application = android.app.Application::class, qualifiers = "w411dp-h891dp-xhdpi")
class ScreenTest {
    @get:Rule val rule = createComposeRule()

    private fun t(id: String, state: String, out: Boolean, text: String = "", file: String = "IMG_2041.jpg", size: Long = 48_200_000, got: Long = 0, hub: Long = 0, error: String = "") =
        Transfer(id, if (out) "me" else "x", if (out) "Pixel" else "Arch", if (out) "x" else "me", if (out) "Tab S6" else "Pixel", id.toLong(), 1_766_000_000_000, text,
            if (text.isEmpty()) listOf(FileInfo(file, size, hub, got)) else emptyList(), state, false, "", error)

    private val s = Snapshot(true, null, listOf(Device("me", "Pixel", true, true), Device("x", "Arch", true, false), Device("y", "Tab S6", false, false)), listOf(
        t("5", "receiving", false, file = "lecture-recording.mp4", size = 1_240_000_000, got = 520_000_000), t("4", "stored", true),
        t("3", "delivered", false, text = "https://example.com/some/article"), t("2", "delivered", true, file = "thesis-draft-v4-with-a-really-long-file-name-from-supervisor.pdf"),
        t("1", "failed", true, error = "Drop was closed while sending")))

    private fun shot(name: String, content: @Composable () -> Unit) {
        rule.setContent { DropTheme { content() } }
        val dir = System.getProperty("drop.shots")
        if (!dir.isNullOrEmpty()) File(dir, "$name.png").outputStream().use { rule.onRoot().captureToImage().asAndroidBitmap().compress(Bitmap.CompressFormat.PNG, 100, it) }
    }

    @Test fun home() {
        var cancelled = ""
        shot("home") { Home(s, listOf(Card("Allow notifications to hear when files arrive", "Allow") {}), { it.id == "3" }, Actions(cancel = { cancelled = it.id })) }
        rule.onAllNodesWithText("Cancel")[0].performClick()
        assertEquals("5", cancelled)
    }

    @Test @Config(qualifiers = "w411dp-h891dp-night-xhdpi") fun homeDark() = shot("home-dark") { Home(s, emptyList(), { false }, Actions()) }

    @Test fun offline() = shot("offline") { Home(Snapshot(false, "Can't reach your VPS. Is Tailscale on?"), emptyList(), { false }, Actions()) }

    @Test fun share() {
        var to = emptySet<String>()
        shot("share") { Surface(Modifier.fillMaxWidth()) { ShareSheet("3 files", s, false) { to = it } } }
        rule.onNodeWithText("Send").assertIsNotEnabled()
        rule.onNodeWithText("Arch").performClick()
        rule.onNodeWithText("Tab S6").performClick()
        rule.onNodeWithText("Send").performClick()
        assertEquals(setOf("x", "y"), to)
    }

    @Test fun compose() = shot("compose") { Surface(Modifier.fillMaxWidth()) { ComposeSheet(s.devices[1], {}, {}, {}) } }

    @Test fun setup() {
        var saved = ""
        shot("setup") { Setup("") { saved = it; hubAddress(it) != null } }
        rule.onNodeWithText("Connect").assertIsNotEnabled()
        rule.onNode(hasSetTextAction()).performTextInput("not an address")
        rule.onNodeWithText("Connect").performClick()
        rule.onNodeWithText("That is not a valid address").assertExists()
        rule.onNode(hasSetTextAction()).performTextReplacement("my-server")
        rule.onNodeWithText("Connect").performClick()
        assertEquals("my-server", saved)
    }

    @Test fun addresses() {
        for ((typed, want) in mapOf(
            "100.64.0.1" to "http://100.64.0.1:8484", " my-server:9000/ " to "http://my-server:9000", "http://vps/x?y#z" to "http://vps:8484",
            "http://vps:80" to "http://vps" /* 80 is the default */, "https://vps.example.ts.net" to "https://vps.example.ts.net", "two words" to null, "" to null, "ftp://vps" to null,
        )) assertEquals(typed, want, hubAddress(typed))
    }

    /** The whole app, starting without a server as the public build does. */
    @Test @Config(application = App::class) fun firstLaunch() {
        val c = androidx.test.core.app.ApplicationProvider.getApplicationContext<App>()
        assertEquals("", c.phone.hub)
        androidx.test.core.app.ActivityScenario.launch(MainActivity::class.java).use {
            rule.onNode(hasSetTextAction()).performTextInput("127.0.0.1:1")
            rule.onNodeWithText("Connect").performClick()
            rule.waitUntil(10_000) { rule.onAllNodesWithText("Change server address").fetchSemanticsNodes().isNotEmpty() }
            assertEquals("http://127.0.0.1:1", c.phone.hub)
        }
        assertEquals("remembered after a restart", "http://127.0.0.1:1", Phone(c).hub)
    }
}
