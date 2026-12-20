#!/bin/sh
# Adds "Send with Drop" to the right-click Scripts menu in Nautilus.
set -eu
[ -x "$HOME/.local/bin/drop" ] || { echo "Install Drop first, then run this again." >&2; exit 1; }
missing=
for c in zenity notify-send; do command -v $c >/dev/null || missing="$missing $c"; done
[ -z "$missing" ] || { echo "Missing:$missing. Run: sudo pacman -S --needed zenity libnotify" >&2; exit 1; }
dir="${XDG_DATA_HOME:-$HOME/.local/share}/nautilus/scripts"
mkdir -p "$dir"
cat > "$dir/Send with Drop" <<'EOF'
#!/bin/bash
drop="$HOME/.local/bin/drop"
export TMPDIR=/var/tmp   # folders are zipped here, not in RAM

files=()
for f in "$@"; do files+=("$PWD/$f"); done
[ ${#files[@]} -gt 0 ] || exit

mapfile -t devices < <("$drop" devices 2>/dev/null | grep -v 'this device$' | sed -E 's/ +[^ ]+ +(online|offline)$//')
if [ ${#devices[@]} -eq 0 ]; then
  notify-send -a Drop "Drop" "No devices found. Is Tailscale on?"
  exit 1
fi

to=$(zenity --list --title="Send with Drop" --text="Send to" --column="Device" "${devices[@]}")
[ -n "$to" ] || exit

notify-send -a Drop "Drop" "Sending to $to…"
result=$("$drop" "${files[@]}" "$to" 2>&1 | tr '\r' '\n' | tail -n 1 | sed 's/\x1b\[K//g')
notify-send -a Drop "Drop" "$result"
EOF
chmod +x "$dir/Send with Drop"
echo "Done. In Nautilus: select files, right-click, Scripts, Send with Drop."
