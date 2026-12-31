package detector

import (
	"hash/maphash"
	"regexp"
)

// knownExecutables remembers the path each running program was started from, because
// an upgrade changes what the system reports for it: npm renames the package folder
// first, and macOS reports no path once the file is deleted (#1033).
type knownExecutables struct {
	seed     maphash.Seed
	programs map[processID]knownProgram
}

type processID struct {
	pid        int32
	createTime int64
}

type knownProgram struct {
	arguments uint64 // hash of the name and arguments, which exec changes
	exe       string
}

func newKnownExecutables() *knownExecutables {
	return &knownExecutables{seed: maphash.MakeSeed()}
}

// keep puts the remembered path back where processes, one full scan, has none or npm's
// hidden name for it. Any other path is taken as it is, because a program can also exec
// another one with the same name and arguments. Processes that are gone are forgotten.
func (k *knownExecutables) keep(processes []Process) {
	programs := make(map[processID]knownProgram, len(k.programs))
	for i := range processes {
		proc := &processes[i]
		if proc.CreateTime.IsZero() {
			continue // the next process with this pid would look the same
		}
		id := processID{proc.Pid, proc.CreateTime.UnixNano()}
		arguments := k.hashArguments(proc)
		known, ok := k.programs[id]
		if ok && known.arguments == arguments && (proc.Exe == "" || retiredByNpm(known.exe, proc.Exe)) {
			proc.Exe = known.exe
		}
		if proc.Exe != "" {
			programs[id] = knownProgram{arguments, proc.Exe}
		}
	}
	k.programs = programs
}

func (k *knownExecutables) hashArguments(proc *Process) uint64 {
	var h maphash.Hash
	h.SetSeed(k.seed)
	for _, s := range [...]string{proc.Name, proc.Argv0, proc.Cmdline} {
		h.WriteString(s)
		h.WriteByte(0)
	}
	for _, s := range proc.Argv {
		h.WriteString(s)
		h.WriteByte(0)
	}
	return h.Sum64()
}

// npmRetired is the name npm gives a folder while it replaces it, such as ".cli-kGEO4K7y" for "cli".
var npmRetired = regexp.MustCompile(`/\.([^/]+)-[A-Za-z0-9]{8}\b`)

// retiredByNpm reports whether exe is known after npm renamed a folder in it.
func retiredByNpm(known, exe string) bool {
	return len(exe) > len(known) &&
		npmRetired.ReplaceAllString(exe, "/$1") == npmRetired.ReplaceAllString(known, "/$1")
}
