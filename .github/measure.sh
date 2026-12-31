#!/bin/bash
# Throwaway measurement for #1030. Everything is below the runner's home.
U=termp.service
dir="$HOME/.config/systemd/user"
unit="$dir/$U"
wants="$dir/default.target.wants/$U"
odd="$HOME/odd"
mkdir -p "$dir/default.target.wants" "$odd"

run() { # systemctl call: name, exit, text
  local out code=0
  out=$(timeout 30 systemctl --user "$@" 2>&1) || code=$?
  printf '    %-28s exit %s  %s\n' "${*/$U/}" "$code" "$(printf %s "$out" | tr '\n' '|')"
}
state() {
  local link=nolink item=noitem
  [ -L "$wants" ] && link=LINK
  { [ -e "$unit" ] || [ -L "$unit" ]; } && item=ITEM
  local pid act en load
  pid=$(timeout 10 systemctl --user show -p MainPID --value $U 2>&1)
  load=$(timeout 10 systemctl --user show -p LoadState --value $U 2>&1)
  act=$(timeout 10 systemctl --user is-active $U 2>&1); act="$act($?)"
  en=$(timeout 10 systemctl --user is-enabled $U 2>&1); en="$en($?)"
  printf '      => load=%s active=%s pid=%s %s %s enabled=%s\n' "$load" "$act" "$pid" "$link" "$item" "$(printf %s "$en" | tr '\n' '|')"
}
clean() {
  chmod -f 755 "$unit.d" "$dir/default.target.wants"
  timeout 30 systemctl --user stop $U 2>/dev/null
  rm -rf "$unit" "$unit.d" "$wants" "$odd"
  mkdir -p "$odd"
  timeout 30 systemctl --user daemon-reload
  timeout 30 systemctl --user reset-failed $U 2>/dev/null
}
good() { printf '[Unit]\nDescription=measure\n\n[Service]\nExecStart=/bin/sleep 3600\nRestart=on-failure\n\n[Install]\nWantedBy=default.target\n' >"$unit"; }
place() {
  case $1 in
    dropin-folder) mkdir -m 0 "$unit.d"; return ;;
    dropin-file) mkdir "$unit.d"; echo mine >"$unit.d/a.conf"; chmod 0 "$unit.d/a.conf"; return ;;
    wants-readonly) chmod 555 "$dir/default.target.wants"; return ;;
    own) return ;;
  esac
  rm -f "$unit"
  case $1 in
    unreadable) echo mine >"$unit"; chmod 0 "$unit" ;;
    garbage) echo mine >"$unit" ;;
    unreadable-link) echo mine >"$odd/mine"; chmod 0 "$odd/mine"; ln -s "$odd/mine" "$unit" ;;
    socket) (cd "$dir" && perl -MIO::Socket::UNIX -e 'IO::Socket::UNIX->new(Local => $ARGV[0], Listen => 1) or die $!' $U) ;;
    empty-folder) mkdir "$unit" ;;
    filled-folder) mkdir "$unit"; touch "$unit/mine" ;;
    link-to-folder) mkdir "$odd/f"; touch "$odd/f/mine"; ln -s "$odd/f" "$unit" ;;
    link-to-null) ln -s /dev/null "$unit" ;;
    link-loop) ln -s $U "$unit" ;;
    dangling) ln -s "$odd/missing" "$unit" ;;
  esac
}
setup() { # kind service
  clean
  good
  timeout 30 systemctl --user daemon-reload
  case $2 in
    never) ;;
    stopped*) timeout 30 systemctl --user enable $U 2>/dev/null ;;
    running*) timeout 30 systemctl --user enable --now $U 2>/dev/null ;;
  esac
  place "$1"
  case $2 in *-reloaded|never) timeout 30 systemctl --user daemon-reload ;; esac
}
remove() { rm -f "$unit" 2>/dev/null || rmdir "$unit" 2>/dev/null; }

systemctl --version | head -n 1
for kind in own unreadable unreadable-link socket empty-folder filled-folder link-to-folder link-to-null link-loop dangling garbage dropin-folder dropin-file wants-readonly; do
  for service in running running-reloaded stopped stopped-reloaded never; do
    echo "=== $kind / $service"
    setup $kind $service; state
    echo "  A: disable --now, stop, remove, daemon-reload, disable"
    run disable --now $U; state
    run stop $U; state
    remove; run daemon-reload; state
    run disable $U; state
    setup $kind $service
    echo "  B: stop, disable, remove, daemon-reload"
    run stop $U; state
    run disable $U; state
    remove; run daemon-reload; state
    setup $kind $service
    echo "  C: remove, daemon-reload, disable --now, rm link"
    remove; run daemon-reload; state
    run disable --now $U; state
    rm -f "$wants"; run daemon-reload; state
    run stop $U; state
  done
done
clean
