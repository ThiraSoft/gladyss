#!/bin/sh
# Construit la bulle de dictée et la lance avec la session. À relancer après
# un git pull.
set -eu
cd "$(dirname "$0")"
for outil in go pw-record wl-copy; do
  command -v "$outil" >/dev/null || { echo "il manque $outil" >&2; exit 1; }
done
unites="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
mkdir -p "$HOME/.local/bin" "$unites"
go build -trimpath -ldflags="-s -w" -o "$HOME/.local/bin/dictee.neuf" .
mv "$HOME/.local/bin/dictee.neuf" "$HOME/.local/bin/dictee"
install -m 644 dictee.service "$unites/dictee.service"
systemctl --user daemon-reload
systemctl --user enable dictee.service
systemctl --user restart dictee.service
echo "dictée installée : Inser"
