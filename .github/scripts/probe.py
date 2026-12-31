# Throwaway probe. Prints ASCII only.
import ctypes, os, re, shutil, subprocess, sys, time

TASK = r'\Terminal Presence\termp'
k32 = ctypes.windll.kernel32
WORK = os.path.join(os.environ['RUNNER_TEMP'], 'probe')
os.makedirs(WORK, exist_ok=True)
SRC = os.path.abspath('out')
n = 0


def raw(args, env=None, timeout=90):
    """Run with stdout+stderr sent to a file; return exit code and raw bytes."""
    global n
    n += 1
    path = os.path.join(WORK, f'{n}.out')
    with open(path, 'wb') as f:
        try:
            code = subprocess.run(args, stdout=f, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL, env=env, timeout=timeout).returncode
        except subprocess.TimeoutExpired:
            code = 'TIMEOUT'
    with open(path, 'rb') as f:
        return code, f.read()


def show(label, code, out):
    print(f'  [{label}] exit={code}')
    for line in out.decode('utf-8', 'backslashreplace').splitlines():
        if line.strip():
            print('      ' + ascii(line)[1:-1].replace('\\\\', '\\'))


def ps(script, exe='pwsh'):
    code, out = raw([exe, '-NoProfile', '-NonInteractive', '-Command', script])
    return out.decode('utf-8', 'backslashreplace').strip()


def esc(name):
    return ps(name + ' | ForEach-Object { -join ($_.ToCharArray() | ForEach-Object { if ([int]$_ -gt 126) { "<U+{0:X4}>" -f [int]$_ } else { $_ } }) }')


def element(data, tag):
    """The raw bytes of one element, whether the text is one or two bytes a letter."""
    for enc in ('ascii', 'utf-16-le'):
        a, b = f'<{tag}>'.encode(enc), f'</{tag}>'.encode(enc)
        i = data.find(a)
        if i >= 0:
            return data[i:data.find(b, i) + len(b)]
    return b''


def dump(label, data):
    print(f'  [{label}] {len(data)} bytes; first 64: {data[:64].hex(" ")}')
    for tag in ('Command', 'UserId'):
        e = element(data, tag)
        print(f'      <{tag}> raw: {ascii(e)}')
        if tag == 'Command':
            print(f'      <{tag}> hex: {e.hex(" ")}')


def set_cp(cp):
    ok = k32.SetConsoleOutputCP(cp) and k32.SetConsoleCP(cp)
    print(f'  console code page asked {cp}: ok={bool(ok)} now={k32.GetConsoleOutputCP()}; {raw(["chcp.com"])[1]!r}')


def query():
    return raw(['schtasks', '/Query', '/TN', TASK, '/XML'])


def cleanup():
    raw(['schtasks', '/End', '/TN', TASK])
    raw(['schtasks', '/Delete', '/TN', TASK, '/F'])
    raw(['taskkill', '/F', '/IM', 'termp.exe'])
    raw(['taskkill', '/F', '/IM', 'termpw.exe'])
    time.sleep(1)


def layout(name):
    base = rf'C:\Users\{name}\AppData\Local'
    d = base + r'\Programs\termp'
    os.makedirs(d, exist_ok=True)
    os.makedirs(base + r'\Temp', exist_ok=True)
    for f in ('termp.exe', 'termpw.exe'):
        shutil.copy(os.path.join(SRC, f), d)
    return d + r'\termp.exe', dict(os.environ, TEMP=base + r'\Temp', TMP=base + r'\Temp')


def stored():
    print('  [stored by Task Scheduler] Execute:', esc("(Get-ScheduledTask -TaskPath '\\Terminal Presence\\' -TaskName termp).Actions[0].Execute"))
    print('  [Export-ScheduledTask] Command:', esc("([xml](Export-ScheduledTask -TaskPath '\\Terminal Presence\\' -TaskName termp)).Task.Actions.Exec.Command"))


def running():
    time.sleep(3)
    print('  [processes]', esc("Get-CimInstance Win32_Process -Filter \"Name LIKE 'termp%'\" | ForEach-Object { \"$($_.Name) $($_.ExecutablePath) :: $($_.CommandLine)\" }").replace('\r\n', ' || '))
    print('  [task info]', ps("$i = Get-ScheduledTaskInfo -TaskPath '\\Terminal Presence\\' -TaskName termp; \"LastTaskResult=$($i.LastTaskResult) LastRunTime=$($i.LastRunTime) State=$((Get-ScheduledTask -TaskPath '\\Terminal Presence\\' -TaskName termp).State)\""))


def full(label, name, cp):
    print(f'\n===== FULL {label} cp{cp} =====')
    set_cp(cp)
    termp, env = layout(name)
    t = lambda *a: show('termp ' + ' '.join(a), *raw([termp, *a], env))
    t('autostart', 'install')
    stored()
    running()
    code, data = query()
    dump('schtasks /XML to a file', data)
    t('autostart', 'status')
    t('status')
    t('autostart', 'install')
    t('autostart', 'disable')
    t('autostart', 'enable')
    t('stop')
    raw(['schtasks', '/End', '/TN', TASK])
    show('schtasks /Run', *raw(['schtasks', '/Run', '/TN', TASK]))
    running()
    t('autostart', 'uninstall')
    print('  task still registered:', query()[0] == 0)
    t('autostart', 'uninstall', '--force')
    print('  task still registered:', query()[0] == 0)
    cleanup()


def capture(label, name):
    """One task, read under several console code pages, by several routes."""
    print(f'\n===== CAPTURE {label} =====')
    termp, env = layout(name)
    raw([termp, 'autostart', 'install'], env)
    stored()
    for cp in (437, 850, 1252, 932, 936, 949, 1251, 65001):
        set_cp(cp)
        code, data = query()
        print(f'  <Command> under cp{cp}: {ascii(element(data, "Command"))}')
        show('autostart status', *raw([termp, 'autostart', 'status'], env))
    set_cp(437)
    # No console at all, as for a program started by a GUI.
    path = os.path.join(WORK, 'noconsole.xml')
    with open(path, 'wb') as f:
        subprocess.run(['schtasks', '/Query', '/TN', TASK, '/XML'], stdout=f, creationflags=0x08000000, timeout=60)
    dump('CREATE_NO_WINDOW', open(path, 'rb').read())
    for route, args in {
        'cmd redirect': f'cmd /d /c schtasks /Query /TN "{TASK}" /XML > "{WORK}\\r.xml"',
        'pwsh 7 redirect': ['pwsh', '-NoProfile', '-Command', f'schtasks /Query /TN "{TASK}" /XML > "{WORK}\\r.xml"'],
        'Windows PowerShell 5.1 redirect': ['powershell', '-NoProfile', '-Command', f'schtasks /Query /TN "{TASK}" /XML > "{WORK}\\r.xml"'],
    }.items():
        subprocess.run(args, timeout=60)
        dump(route, open(WORK + r'\r.xml', 'rb').read())
    # What rollback does: the captured bytes handed back to /Create.
    code, data = query()
    snap = WORK + r'\snap.xml'
    open(snap, 'wb').write(data)
    show('schtasks /Create from the captured bytes', *raw(['schtasks', '/Create', '/TN', TASK, '/XML', snap, '/F']))
    stored()
    cleanup()


def account(user):
    """termp under a plain folder, the task owned by an account with a non-ASCII name."""
    print(f'\n===== ACCOUNT {ascii(user)} with termp in a plain folder =====')
    set_cp(437)
    termp, env = layout('Jose')
    print(ps(f"$p = ConvertTo-SecureString ('Aa1!' + [guid]::NewGuid()) -AsPlainText -Force; New-LocalUser -Name ([regex]::Unescape('{user.encode('unicode_escape').decode()}')) -Password $p | Out-Null; 'created'"))
    who = f"{os.environ['COMPUTERNAME']}\\{user}"
    xml = f'''<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Terminal Presence autostart</Description></RegistrationInfo>
  <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>{who}</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>{who}</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings><Enabled>true</Enabled></Settings>
  <Actions Context="Author"><Exec><Command>{os.path.dirname(termp)}\\termpw.exe</Command></Exec></Actions>
</Task>
'''
    p = WORK + r'\acct.xml'
    open(p, 'wb').write(b'\xff\xfe' + xml.encode('utf-16-le'))
    show('schtasks /Create', *raw(['schtasks', '/Create', '/TN', TASK, '/XML', p, '/F']))
    code, data = query()
    dump('schtasks /XML', data)
    print('      whole XML:', ascii(data))
    show('autostart status', *raw([termp, 'autostart', 'status'], env))
    show('autostart disable', *raw([termp, 'autostart', 'disable'], env))
    cleanup()


sys.stdout.reconfigure(encoding='ascii', errors='backslashreplace', line_buffering=True)
print('console cp at start:', k32.GetConsoleOutputCP(), 'ACP', k32.GetACP(), 'OEMCP', k32.GetOEMCP())
if not k32.GetConsoleOutputCP():
    print('no console; AllocConsole:', k32.AllocConsole(), k32.GetConsoleOutputCP())
default = k32.GetConsoleOutputCP()
names = {'ascii': 'Jose', 'e-acute': 'Jos\u00e9', 'cjk': '\u674e\u660e', 'emoji': 'a\U0001F600b'}
failures = 0
jobs = [lambda l=l, nm=nm, cp=cp: full(l, nm, cp) for cp in dict.fromkeys((k32.GetOEMCP(), default, 65001)) for l, nm in names.items()]
jobs += [lambda l=l, nm=nm: capture(l, nm) for l, nm in names.items()]
jobs += [lambda: account('Ren\u00e9e')]
for job in jobs:
    try:
        job()
    except Exception as e:
        failures += 1
        print('  PROBE ERROR', ascii(repr(e)))
        cleanup()
print('\nprobe errors:', failures)
