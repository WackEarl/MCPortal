package procmem

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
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

func TestTreeUsageSumsTheTreeAndTheGroup(t *testing.T) {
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
	procs, err := readProcs(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, ok := treeUsage(procs, 100)
	if !ok {
		t.Fatal("treeUsage ok = false")
	}
	if want := int64(5000+20000+3000+2000+700) * 1024; u.RSS != want {
		t.Errorf("RSS = %d, want %d", u.RSS, want)
	}
}

func TestTreeUsageUnknownRoot(t *testing.T) {
	dir := t.TempDir()
	writeProc(t, dir, 1, "init", 0, 1, 1000)
	procs, err := readProcs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := treeUsage(procs, 42); ok {
		t.Error("ok = true for a root that does not exist")
	}
	if _, err := readProcs(filepath.Join(dir, "missing")); err == nil {
		t.Error("no error without /proc")
	}
}

func TestTreesOfARealProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = nil
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	got := Trees([]int{cmd.Process.Pid, 0})
	if got[cmd.Process.Pid].RSS <= 0 {
		t.Errorf("Trees = %v; want a positive size", got)
	}
	if _, ok := got[0]; ok {
		t.Error("Trees has a usage for root 0")
	}
}

func TestParseStatRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "12 no parens", "12 (x) S", "12 (x) S a b"} {
		if _, ok := parseStat(s); ok {
			t.Errorf("parseStat(%q) ok = true", s)
		}
	}
}

func writeProcCPU(t *testing.T, dir string, pid, ppid, pgid int, utime, stime, cutime, cstime, start uint64) {
	t.Helper()
	writeProc(t, dir, pid, "p", ppid, pgid, 100)
	stat := fmt.Sprintf("%d (p) S %d %d %d 0 -1 4194560 100 0 0 0 %d %d %d %d 20 0 1 0 %d 1000 10\n", pid, ppid, pgid, pgid, utime, stime, cutime, cstime, start)
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid), "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTreeUsageSumsCPUTimeOfTheTree(t *testing.T) {
	dir := t.TempDir()
	writeProcCPU(t, dir, 1, 0, 1, 1, 1, 0, 0, 5)
	writeProcCPU(t, dir, 100, 1, 100, 10, 5, 3, 2, 900) // root, children that ended: 3+2
	writeProcCPU(t, dir, 101, 100, 100, 20, 1, 0, 0, 901)
	writeProcCPU(t, dir, 102, 1, 100, 7, 0, 0, 0, 902) // reparented, same group
	writeProcCPU(t, dir, 200, 1, 200, 999, 999, 0, 0, 903)
	procs, err := readProcs(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, ok := treeUsage(procs, 100)
	if !ok {
		t.Fatal("ok = false")
	}
	if want := uint64(10 + 5 + 3 + 2 + 20 + 1 + 7); u.Ticks != want {
		t.Errorf("Ticks = %d, want %d", u.Ticks, want)
	}
	if u.Start != 900 || u.RSS != 300*1024 {
		t.Errorf("Start, RSS = %d, %d; want 900, %d", u.Start, u.RSS, 300*1024)
	}
}

func TestCPUMeterPercentBetweenSamples(t *testing.T) {
	m := NewCPUMeter()
	t0 := time.Unix(1000, 0)
	u := func(ticks, start uint64) map[int]Usage { return map[int]Usage{10: {Ticks: ticks, Start: start}} }

	if got := m.Update(t0, u(100, 1)); len(got) != 0 {
		t.Errorf("first sample = %v, want no percentage", got)
	}
	// 250 ticks in 5 s = 2.5 s of CPU = 50 %.
	if got := m.Update(t0.Add(5*time.Second), u(350, 1)); got[10] != 50 {
		t.Errorf("second sample = %v, want 50", got)
	}
	// Too soon: no value, and the older sample stays the reference.
	if got := m.Update(t0.Add(5100*time.Millisecond), u(360, 1)); len(got) != 0 {
		t.Errorf("sample after 0.1 s = %v, want none", got)
	}
	if got := m.Update(t0.Add(10*time.Second), u(600, 1)); got[10] != 50 {
		t.Errorf("sample after 5 s = %v, want 50 (250 ticks in 5 s)", got)
	}
	// The server restarted: the root is a new process, no comparison.
	if got := m.Update(t0.Add(15*time.Second), u(5, 2)); len(got) != 0 {
		t.Errorf("after a restart = %v, want none", got)
	}
	// Gone: forgotten, so it starts over when it returns.
	m.Update(t0.Add(20*time.Second), map[int]Usage{})
	if got := m.Update(t0.Add(25*time.Second), u(50, 2)); len(got) != 0 {
		t.Errorf("returned root = %v, want none", got)
	}
}
