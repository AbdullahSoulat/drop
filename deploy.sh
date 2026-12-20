#!/bin/bash
# Builds what the hub serves and (re)starts it. Usage: ./deploy.sh [APP_VERSION]
# With APP_VERSION (higher than the last one) the Android app is rebuilt too.
set -euo pipefail
cd "$(dirname "$0")"
ADDR=${DROP_ADDR:-$(tailscale ip -4):8484}
T=$HOME/.local/share/drop-toolchain D=$HOME/.local/share/drop
export CGO_ENABLED=0
if [ -d "$T" ]; then # private copies of the build tools, if present
  export JAVA_HOME=$T/jdk ANDROID_HOME=$T/sdk PATH=$T/go/bin:$T/jdk/bin:$T/gradle/bin:$PATH
fi
mkdir -p "$D/dist" "$D/data" "$HOME/.config/systemd/user"; chmod 700 "$D/data"
go build -trimpath -ldflags='-s -w' -o "$D/dist/.new" . && mv "$D/dist/.new" "$D/dist/drop-linux-amd64"
sed "s|@HUB@|http://$ADDR|" install.sh.in > "$D/dist/install.sh"
cp nautilus.sh "$D/dist/nautilus.sh"
if [ $# -gt 0 ]; then
  K=$HOME/.local/share/drop-keys
  export DROP_SIGNING=$K/signing.properties
  if [ ! -e "$DROP_SIGNING" ]; then # a signing key of your own, made once
    (umask 077; mkdir -p "$K"
     PW=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n'); export PW
     keytool -genkeypair -keystore "$K/drop.p12" -storetype PKCS12 -storepass:env PW -alias drop -keyalg RSA -keysize 3072 -validity 18250 -dname CN=Drop
     printf 'storeFile=%s\npassword=%s\n' "$K/drop.p12" "$PW" > "$DROP_SIGNING")
    echo "Made a signing key in $K. Back it up."
  fi
  (cd android && gradle --console=plain -q assembleRelease "-PdropVersion=$1" "-PdropHub=http://$ADDR")
  cp android/app/build/outputs/apk/release/app-release.apk "$D/dist/drop.apk"
  echo "$1" > "$D/dist/app-version"
fi
cp "$D/dist/drop-linux-amd64" "$D/hub.new" && mv "$D/hub.new" "$D/hub"
cat > "$HOME/.config/systemd/user/drop-hub.service" <<UNIT
[Unit]
Description=Drop hub
StartLimitIntervalSec=0

[Service]
ExecStart=%h/.local/share/drop/hub hub -listen $ADDR -data %h/.local/share/drop/data -dist %h/.local/share/drop/dist
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
UNIT
systemctl --user daemon-reload
systemctl --user enable -q drop-hub.service
systemctl --user restart drop-hub.service
echo "Drop is at http://$ADDR"
