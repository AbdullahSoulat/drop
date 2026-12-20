# Drop

Send files, text and links between your own devices over [Tailscale](https://tailscale.com),
and actually know when they have arrived.

- **Direct when possible.** Files go straight from one device to the other.
- **Held when not.** If the receiver is offline, your server keeps the file and
  delivers it later.
- **Resumes.** A transfer that is cut off continues from the same byte, even if
  it switches between the direct route and the server.
- **Honest status.** "Delivered" means the other device has the whole file.

It has an Android app (in the share sheet), a `drop` command and background
receiver for Linux, a Nautilus menu entry, and a web page for everything else.

This is a young personal project. Expect rough edges.

## What you need

- An always-on x86-64 Linux machine on your tailnet, with systemd, for the hub
- Go 1.27 or newer
- Only to build the Android app yourself: JDK 21, Gradle 9.5 or newer, and the
  Android SDK (`ANDROID_HOME` set)

## Set up

On the server:

    ./deploy.sh

This starts the hub as a user service on port 8484 of the machine's Tailscale
address. No root needed. Run `loginctl enable-linger` once so it keeps running
after you log out.

Then open `http://<server's Tailscale IP>:8484` on each device and follow
"Set up another device". The Android app comes from this repository's
[releases](https://github.com/AbdullahSoulat/drop/releases/latest) and asks for
your server's address the first time. On Linux with Nautilus, also run:

    curl -fsS http://<server's Tailscale IP>:8484/dl/nautilus.sh | sh

### Building the app yourself

`./deploy.sh 1` also builds the Android app with your server's address built in,
and the hub then serves that instead. The first build creates your own signing
key. **Back up `~/.local/share/drop-keys`:** without it, updating the app means
uninstalling it first. Never commit it. Moving between your own build and the
released one also means uninstalling first, because the keys differ.

## Use

    drop photo.jpg notes.pdf pixel     # files, then part of a device name
    drop ~/some/folder pixel           # arrives as folder.zip
    drop text pixel "https://..."
    drop devices

On Android: Share, then Drop. Received files go to `Downloads/Drop`.

The web page always sends through the server; the app and the command go direct.

## How it works

Receivers pull each file, first from the sender and otherwise from the hub. The
hub asks the sender to upload when the receiver is away or the direct route
makes no progress for 8 seconds, and the receiver can download while that
upload is still running. The hub deletes its copy on delivery or after 7 days.

## Security

- There are no accounts. The hub recognises devices by their Tailscale address
  and admits only those owned by the same Tailscale user as the hub itself.
- Any program on one of those devices can therefore use the hub as that device.
- It listens on the Tailscale address only and speaks plain HTTP, relying on
  Tailscale's encryption. Do not expose it any other way.
- Files waiting on the hub are not encrypted on its disk.

## Development

- `*.go`: the hub and the `drop` command, one binary
- `web/`: the web page, built into the hub
- `android/`: the Android app

Run `./deploy.sh` to update the hub, or `./deploy.sh N` with a higher version
number to also offer phones an app update. Tests:

    go test .
    go build -tags testhub -o build/testhub .
    cd android && DROP_TEST_HUB=$PWD/../build/testhub gradle testDebugUnitTest

## License

[MIT](LICENSE)
