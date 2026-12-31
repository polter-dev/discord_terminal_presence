"""Throwaway: upgrade a running npm tool and record what the OS and termp see.

usage: scout.py <mode> <command> <package>
modes: npm, yarn (upgrade by hand while it runs), self (only wait for the tool's own updater),
       standin (no package: a small Go program at the paths of the install script and Homebrew)
"""
import json, os, pty, re, shutil, signal, subprocess, sys, threading, time, fcntl, termios, struct

T = os.path.realpath(os.environ["SCOUT_T"])
LINUX = sys.platform.startswith("linux")
mode, cmd, pkg = sys.argv[1], sys.argv[2], (sys.argv[3] if len(sys.argv) > 3 else "")
W = os.path.join(T, mode + "-" + cmd)
P = os.path.join(W, "prefix")
HOME = os.path.join(W, "home")
PROJ = os.path.join(W, "proj")
for d in (P, HOME, PROJ):
    os.makedirs(d, exist_ok=True)
GO, STOP = os.path.join(W, "go"), os.path.join(W, "stop")


def say(*a):
    ms = time.time()
    print(time.strftime("%H:%M:%S", time.localtime(ms)) + ".%03d" % (ms % 1 * 1000), *a, flush=True)


def env(quiet=True):
    e = {k: v for k, v in os.environ.items() if not k.startswith(("GITHUB_", "ACTIONS_", "RUNNER_", "TERMP_", "CI"))}
    e.update(HOME=HOME, npm_config_prefix=P, npm_config_cache=os.path.join(T, "npmcache"), TERM="xterm-256color",
             npm_config_fund="false", npm_config_audit="false", npm_config_update_notifier="false",
             XDG_CONFIG_HOME=HOME + "/c", XDG_DATA_HOME=HOME + "/d", XDG_CACHE_HOME=HOME + "/k", XDG_STATE_HOME=HOME + "/s",
             PATH=P + "/bin:" + os.environ["PATH"], DISCORD_IPC_PATH=T + "/no/such/dir")
    if quiet:
        e.update(AMP_SKIP_UPDATE_CHECK="1", KILO_DISABLE_AUTOUPDATE="1", OPENCODE_DISABLE_AUTOUPDATE="1",
                 GROK_DISABLE_AUTOUPDATER="1", DISABLE_AUTOUPDATER="1")
    return e


def out(args, **kw):
    r = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=env(), **kw)
    return r.returncode, r.stdout


def show(title, text, limit=60):
    say(title)
    for line in text.splitlines()[:limit]:
        print("    " + re.sub(r"[^\x20-\x7e]", "?", line), flush=True)


def install(spec):
    if mode == "yarn":
        return ["yarn", "global", "add", "--prefix", P, "--global-folder", W + "/yarn", spec]
    return ["npm", "install", "-g", spec]


def descendants(root):
    _, text = out(["ps", "-axo", "pid=,ppid="])
    kids = {}
    for line in text.splitlines():
        a, b = line.split()
        kids.setdefault(int(b), []).append(int(a))
    todo, found = [root], []
    while todo:
        pid = todo.pop()
        found.append(pid)
        todo += kids.get(pid, [])
    return found


def raw(pid):
    r = {}
    for link in ("exe", "cwd"):
        try:
            r[link] = os.readlink("/proc/%d/%s" % (pid, link))
        except OSError as err:
            r[link] = "error %s" % err.errno
    try:
        r["cmdline"] = open("/proc/%d/cmdline" % pid, "rb").read().decode(errors="replace").split("\0")[:4]
        r["comm"] = open("/proc/%d/comm" % pid).read().strip()
    except OSError as err:
        r["cmdline"] = "error %s" % err.errno
    return json.dumps(r)


def snapshot(title, pids):
    say("RAW", title)
    for pid in pids:
        if LINUX:
            print("    pid=%d %s" % (pid, raw(pid)), flush=True)
        else:
            _, a = out(["ps", "-o", "pid=,ucomm=,command=", "-p", str(pid)])
            print("    ps: " + a.strip()[:300], flush=True)
            _, b = out(["lsof", "-a", "-p", str(pid), "-d", "cwd,txt", "-Fftn"])
            names = [l for l in b.splitlines() if l.startswith("n") and (W in l or "error" in l.lower())]
            for l in names[:6]:
                print("    lsof: " + l[1:], flush=True)


def folders():
    """Names in every node_modules folder (and scope folder) of the global prefix."""
    found = []
    for base in (P + "/lib/node_modules", W + "/yarn/node_modules"):
        for d in [base] + [os.path.join(base, s) for s in (os.listdir(base) if os.path.isdir(base) else []) if s.startswith("@")]:
            try:
                names = os.listdir(d)
            except OSError:
                continue
            if mode == "yarn":
                names = [n for n in names if d != base and pkg.split("/")[0] in d]
            found += [os.path.relpath(os.path.join(d, n), P if base.startswith(P) else W) for n in names if not n.startswith("@")]
    return sorted(found)


def watch_once(title):
    _, text = out([T + "/termp", "watch", "--once"])
    show("TERMP watch --once, " + title, text, 14)


def version():
    for base in (P + "/lib/node_modules/", W + "/yarn/node_modules/"):
        try:
            return json.load(open(base + pkg + "/package.json"))["version"]
        except (OSError, ValueError):
            pass
    return "none"


def start(argv, e):
    pid, fd = pty.fork()
    if pid == 0:
        os.chdir(PROJ)
        try:
            os.execvpe(argv[0], argv, e)
        finally:
            os._exit(127)
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 120, 0, 0))
    screen = []

    def drain():
        while True:
            try:
                data = os.read(fd, 65536)
            except OSError:
                return
            if not data:
                return
            screen.append(data)
    threading.Thread(target=drain, daemon=True).start()
    return pid, fd, screen


def screen_text(screen):
    text = b"".join(screen).decode(errors="replace")
    text = re.sub(r"\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b\[[0-?]*[ -/]*[@-~]|\x1b.", " ", text)
    return "\n".join(l for l in (re.sub(r"\s+", " ", x).strip() for x in text.splitlines()) if l)[-900:]


def sampler(prefix):
    e = env()
    e.update(SCOUT_PREFIX=prefix, SCOUT_GO=GO, SCOUT_STOP=STOP)
    return subprocess.Popen([T + "/sampler", "-test.run", "^TestScoutSample$", "-test.timeout", "8m"], env=e)


def kill(pids):
    for pid in pids:
        try:
            os.kill(pid, signal.SIGKILL)
            say("killed", pid)
        except ProcessLookupError:
            pass
    try:
        while os.waitpid(-1, os.WNOHANG)[0]:
            pass
    except ChildProcessError:
        pass


def standin():
    shapes = {
        "install script, new file renamed over the old one": (".amp/bin/amp", "replace"),
        "install script, file deleted": (".amp/bin/amp", "delete"),
        "Homebrew, old version folder deleted": ("Cellar/ampcode/1.0/bin/amp", "rmtree"),
        "npm layout, package folder renamed then deleted": ("lib/node_modules/@ampcode/cli/bin/amp", "retire"),
    }
    for title, (rel, how) in shapes.items():
        print("\n##", title, flush=True)
        for f in (GO, STOP):
            if os.path.exists(f):
                os.remove(f)
        path = os.path.join(W, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        shutil.copy(T + "/sleeper", path)
        e = env()
        e["PATH"] = os.path.dirname(path) + ":" + e["PATH"]
        pid, fd, _ = start(["amp"], e)
        s = sampler(W)
        time.sleep(3)
        snapshot("before", [pid])
        watch_once("before")
        open(GO, "w").close()
        if how == "replace":
            shutil.copy(T + "/sleeper", path + ".new")
            os.rename(path + ".new", path)
        elif how == "delete":
            os.remove(path)
        elif how == "rmtree":
            shutil.rmtree(os.path.join(W, "Cellar/ampcode/1.0"))
        else:
            d = os.path.join(W, "lib/node_modules/@ampcode/")
            os.rename(d + "cli", d + ".cli-AbCd1234")
            say("renamed")
            time.sleep(3)
            snapshot("renamed", [pid])
            shutil.rmtree(d + ".cli-AbCd1234")
        say("changed:", how)
        time.sleep(3)
        snapshot("after", [pid])
        watch_once("after")
        open(STOP, "w").close()
        s.wait(timeout=20)
        kill([pid])
        os.close(fd)


def main():
    if mode == "standin":
        return standin()
    show("installer", out([("yarn" if mode == "yarn" else "npm"), "--version"])[1])
    _, latest = out(["npm", "view", pkg, "dist-tags.latest"])
    latest = latest.strip()
    code, text = out(["npm", "view", pkg, "versions", "--json"])
    if code:
        show("npm view failed", text)
        return
    versions = [v for v in json.loads(text) if re.fullmatch(r"\d+\.\d+\.\d+(-g[0-9a-f]+)?", v)]
    i = versions.index(latest) if latest in versions else len(versions) - 1
    old = versions[max(0, i - 5)]
    say("package", pkg, "old", old, "latest", latest)
    code, text = out(install(pkg + "@" + old))
    show("install old, exit %d" % code, text, 25)
    link = os.path.join(P, "bin", cmd)
    say("bin link", link, "->", os.path.realpath(link))
    show("kind", out(["file", "-L", link])[1][:300])
    show("folders", "\n".join(folders()))

    pid, fd, screen = start([cmd], env(quiet=mode != "self"))
    s = sampler(W)
    time.sleep(12)
    pids = descendants(pid)
    snapshot("before", pids)
    show("screen", screen_text(screen), 20)
    watch_once("before")
    if mode == "self":
        # Not told apart from the tool's own children, so everything is followed.
        last, end = folders(), time.time() + 150
        say("installed version", version())
        shown = version()
        while time.time() < end:
            now = folders()
            if now != last:
                say("DIR +%s -%s" % (sorted(set(now) - set(last)), sorted(set(last) - set(now))))
                last = now
            if version() != shown:
                shown = version()
                say("VERSION now", shown)
            time.sleep(0.02)
    else:
        open(GO, "w").close()
        time.sleep(0.3)
        say("UPGRADE", " ".join(install(pkg + "@latest")))
        up = subprocess.Popen(install(pkg + "@latest"), stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=env())
        last, lastraw, done = folders(), {}, 0
        while not done or time.time() < done + 2:
            now = folders()
            if now != last:
                say("DIR +%s -%s" % (sorted(set(now) - set(last)), sorted(set(last) - set(now))))
                last = now
            if LINUX:
                for p in pids:
                    r = raw(p)
                    if lastraw.get(p) != r:
                        lastraw[p] = r
                        say("PROC pid=%d %s" % (p, r))
            if not done and up.poll() is not None:
                done = time.time()
                say("UPGRADE finished, exit", up.returncode, "version", version())
            time.sleep(0.01)
        show("upgrade output", up.stdout.read(), 15)
    time.sleep(4)
    snapshot("after", pids)
    watch_once("after")
    show("screen", screen_text(screen), 12)
    show("folders", "\n".join(folders()))
    open(STOP, "w").close()
    s.wait(timeout=20)
    kill(sorted(set(pids + descendants(pid)), reverse=True))
    os.close(fd)


main()
