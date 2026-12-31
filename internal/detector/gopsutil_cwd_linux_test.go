package detector

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestListerReadsDeletedWorkingDirectory runs the real lister over a fake /proc whose
// working directory link carries the kernel's mark for a deleted folder (#1023).
func TestListerReadsDeletedWorkingDirectory(t *testing.T) {
	proc := t.TempDir()
	pid := os.Getpid() // gopsutil signals the pid to see that it exists
	dir := filepath.Join(proc, fmt.Sprint(pid))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte("Name:\tnvim\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_PROC", proc)

	present := filepath.Join(t.TempDir(), "proj (deleted)")
	if err := os.Mkdir(present, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ link, want string }{
		{"/home/me/proj", "/home/me/proj"},
		{"/home/me/proj (deleted)", "/home/me/proj"},
		{"/home/me/proj (deleted) (deleted)", "/home/me/proj (deleted)"},
		{"/home/me (deleted)/proj", "/home/me (deleted)/proj"},
		{present, present},
		{present + " (deleted)", present},
	} {
		link := filepath.Join(dir, "cwd")
		if err := os.Symlink(tt.link, link); err != nil {
			t.Fatal(err)
		}
		lister := NewGopsutilLister()
		processes, err := lister.List()
		if err != nil || len(processes) != 1 {
			t.Fatalf("List = %d processes, %v; want the fake one", len(processes), err)
		}
		if got := processes[0].Cwd; got != tt.want {
			t.Errorf("List: link %q read as %q, want %q", tt.link, got, tt.want)
		}
		if got := lister.Enrich(Process{Pid: int32(pid)}).Cwd; got != tt.want {
			t.Errorf("Enrich: link %q read as %q, want %q", tt.link, got, tt.want)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
}
