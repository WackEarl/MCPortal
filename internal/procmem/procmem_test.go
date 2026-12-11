package procmem

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

func writeProc(t *testing.T, dir string, pid int, comm string, ppid, pgid, rssKB int) {
	t.Helper()
	d := filepath.Join(dir, strconv.Itoa(pid))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (%s) S %d %d %d 0 -1 4194560 100 0 0 0 1 1 0 0 20 0 1 0 100 1000 10\n", pid, comm, ppid, pgid, pgid)
	if err := os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\t%s\nVmRSS:\t   %d kB\n", comm, rssKB)
	if err := os.WriteFile(filepath.Join(d, "status"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTreeRSSSumsTheTreeAndTheGroup(t *testing.T) {
	dir := t.TempDir()
	writeProc(t, dir, 1, "init", 0, 1, 1000)
	writeProc(t, dir, 100, "npx (node)", 1, 100, 5000)    // root, name with spaces and parentheses
	writeProc(t, dir, 101, "node", 100, 100, 20000)       // child
	writeProc(t, dir, 102, "worker", 101, 100, 3000)      // grandchild
	writeProc(t, dir, 103, "orphan", 1, 100, 2000)        // reparented, still in the group
	writeProc(t, dir, 104, "setsid child", 102, 104, 700) // new group, still a descendant
	writeProc(t, dir, 200, "other", 1, 200, 99999)        // unrelated
	if err := os.MkdirAll(filepath.Join(dir, "sys"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := treeRSS(dir, 100)
	if !ok {
		t.Fatal("treeRSS ok = false")
	}
	if want := int64(5000+20000+3000+2000+700) * 1024; got != want {
		t.Errorf("treeRSS = %d, want %d", got, want)
	}
}

func TestTreeRSSUnknownRoot(t *testing.T) {
	dir := t.TempDir()
	writeProc(t, dir, 1, "init", 0, 1, 1000)
	if _, ok := treeRSS(dir, 42); ok {
		t.Error("ok = true for a root that does not exist")
	}
	if _, ok := treeRSS(filepath.Join(dir, "missing"), 1); ok {
		t.Error("ok = true without /proc")
	}
}

func TestTreeRSSOfARealProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = nil
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	got, ok := TreeRSS(cmd.Process.Pid)
	if !ok || got <= 0 {
		t.Errorf("TreeRSS = %d, %v; want a positive size", got, ok)
	}
	if _, ok := TreeRSS(0); ok {
		t.Error("TreeRSS(0) ok = true")
	}
}

func TestParseStatRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "12 no parens", "12 (x) S", "12 (x) S a b"} {
		if _, ok := parseStat(s); ok {
			t.Errorf("parseStat(%q) ok = true", s)
		}
	}
}
