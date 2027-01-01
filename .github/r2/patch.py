"""patch.py TREE [MUTATION]: add the temporary #1092 diagnostic to a checkout."""
import os, shutil, sys

here = os.path.dirname(os.path.abspath(__file__))
tree = sys.argv[1]
f = os.path.join(tree, "cmd/termp/completion_cursor_test.go")
s = open(f).read()


def one(a, b):
    global s
    assert s.count(a) == 1, (a, s.count(a))
    s = s.replace(a, b)


if len(sys.argv) > 2:
    a, b = {
        "no-pid": ("pid=$(<~/pid);", "rm ~/pid; pid=$(<~/pid);"),
        "nonsense": ("pid=$(<~/pid);", "echo nonsense > ~/pid; pid=$(<~/pid);"),
        "no-prompt": ('zpty -r tab out "*@$N@" || exit 1', 'zpty -r tab out "*@NEVER@" || exit 1'),
        "no-hangup": ("zpty -d tab\n", ""),
    }[sys.argv[2]]
    one(a, b)
else:
    shutil.copy(os.path.join(here, "diag_test.go.txt"), os.path.join(tree, "cmd/termp/diag1092_test.go"))
    one("\tversion, _ := exec", '''\tstartup = map[bool]string{true: "echo $fish_pid > ~/shellpid\\n", false: "echo $$ > ~/shellpid\\n"}[shell == "fish"] + startup
\tversion, _ := exec''')
    one("\tout, runErr := command.CombinedOutput()\n", "\tstart := time.Now()\n\tout, runErr := command.CombinedOutput()\n\tdiag1092(t, shell, home, start)\n")
open(f, "w").write(s)
