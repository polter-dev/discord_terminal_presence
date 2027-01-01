cmds = "autostart install uninstall disable enable start stop status settings watch version update setup config completion".split()
subs = ["init", "bash", "zsh", "fish"]
near = "restart autostarted xinstall star art stall ./start install/".split()
glob = ["", "-v ", "--verbose "]
ends = ["", "-", "--"]
L = []
for g in glob:
    for e in ends + ["s", "i", "un", "--f", "--ve", "-v"]:
        L.append("termp " + g + e)
    for c in cmds + subs + near:
        for e in ends + ["s", "--f"]:
            L.append(f"termp {g}{c} {e}")
        L.append(f"termp {g}{c}")          # the cursor at the end of the word itself
        for w in cmds + subs + (near if g != "--verbose " else []):
            for e in ("", "-"):
                L.append(f"termp {g}{c} {w} {e}")
for c in ("autostart", "config", "completion"):
    for w in cmds + subs + near:
        for f in ("-v", "--verbose", "--force", "--force=true", "-h"):
            for e in ("", "-"):
                L.append(f"termp {c} {f} {w} {e}")
                L.append(f"termp {c} {w} {f} {e}")
pres = ["sudo termp", "sudo -u root termp", "command termp", "env X=1 termp", "X=1 termp", "time termp", "not termp",
        "echo start | termp", "true; termp", "true && termp", "termp autostart; termp", "termp start | termp",
        "if termp", "begin; termp", "echo (termp", "echo $(termp", "/usr/local/bin/termp", "./termp", "termp uninstall & termp"]
tails = ["", "-", "autostart ", "autostart install ", "autostart install -", "-v start ", "--verbose start ", "--verbose start -",
         "-v install -", "config ", "config init -", "completion uninstall ", "uninstall -", "start -", "st", "autostart in"]
for p in pres:
    for t in tails:
        L.append(f"{p} {t}")
L += [
    'termp "autostart" install -', "termp 'autostart' install -", 'termp "autostart" ', 'termp auto"start" install -',
    'termp "autostart install" ', 'termp "autostart install" -', "termp \\install -", 'termp "" install -', 'termp "" ',
    'termp autostart "" -', 'termp autostart "install', 'termp autostart "install" -', "termp 'start' ", 'termp -v "start" ',
    "termp $c ", "termp $c install -", "termp $both -", "termp $both ", "termp $unset ", "termp $unset start ", "termp autostart $unset -",
    "termp $c$unset install -", "termp -v $s ", "termp $s -", "termp {autostart,install} -", "termp (echo autostart) ",
    "termp (echo autostart) install -", "termp $(echo start) ", "termp autostart inst* -", "termp star? ", "termp ~ ", "termp ~/install -",
    "termp -- start ", "termp -- start -", "termp start -- -", "termp autostart install > start ", "termp start > install -",
    "termp start 2>install -", "termp start >", "termp autostart install # -", "termp autostart  install  -", "  termp autostart install -",
    "termp\tautostart\tinstall\t-", "termp \u00e9 install -", "termp a.b* start ", "termp '(start' install -", "termp '[' start ",
    "termp 'x|start' ", "termp 'x|install' -", "termp '.*' ", "termp '.*' -", "termp 'start$' ", "termp '^start' ", "termp '\\\\' start ",
    "termp --verbose=true start ", "termp --verbose autostart --force install -", "termp start -f -d -", "termp start -fd",
    "termp uninstall --all --yes -", "termp foo bar baz install -", "termp -h autostart install -", "termp autostart -h ",
]
seen = dict.fromkeys(L)
with open("/tmp/w/lines", "w") as f:
    f.write("\n".join(seen) + "\n")
print(len(seen), "lines")
