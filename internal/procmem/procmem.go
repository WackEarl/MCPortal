// Package procmem reads the memory use of a process tree from /proc (Linux).
// It is only used when a status is asked for, never polled.
package procmem

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const procRoot = "/proc"

type proc struct {
	ppid, pgid int
	rss        int64 // bytes
}

// TreeRSS returns the resident memory of the process root and of all its
// descendants, in bytes. Descendants are found through the parent links and
// through the process group, so that a process that left its parent (a
// wrapper that exited) is still counted while it stays in the group that the
// server was started in. A root that does not exist any more gives (0, false).
func TreeRSS(root int) (int64, bool) {
	if runtime.GOOS != "linux" || root <= 0 {
		return 0, false
	}
	return treeRSS(procRoot, root)
}

func treeRSS(dir string, root int) (int64, bool) {
	procs, err := readProcs(dir)
	if err != nil {
		return 0, false
	}
	return sumTree(procs, root)
}

// TreesRSS is TreeRSS for several roots from one read of /proc, so that a
// status of many servers reads /proc once. Roots that do not exist are
// missing from the result.
func TreesRSS(roots []int) map[int]int64 {
	out := map[int]int64{}
	if runtime.GOOS != "linux" || len(roots) == 0 {
		return out
	}
	procs, err := readProcs(procRoot)
	if err != nil {
		return out
	}
	for _, root := range roots {
		if rss, ok := sumTree(procs, root); ok && root > 0 {
			out[root] = rss
		}
	}
	return out
}

func sumTree(procs map[int]proc, root int) (int64, bool) {
	if _, ok := procs[root]; !ok {
		return 0, false
	}
	children := map[int][]int{}
	for pid, p := range procs {
		children[p.ppid] = append(children[p.ppid], pid)
	}
	seen := map[int]bool{root: true}
	queue := []int{root}
	for pid, p := range procs {
		if p.pgid == root && !seen[pid] {
			seen[pid] = true
			queue = append(queue, pid)
		}
	}
	var total int64
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		total += procs[pid].rss
		for _, c := range children[pid] {
			if !seen[c] {
				seen[c] = true
				queue = append(queue, c)
			}
		}
	}
	return total, true
}

func readProcs(dir string) (map[int]proc, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[int]proc{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "stat"))
		if err != nil {
			continue // gone in the meantime, or not readable
		}
		p, ok := parseStat(string(b))
		if !ok {
			continue
		}
		p.rss = readRSS(filepath.Join(dir, e.Name(), "status"))
		out[pid] = p
	}
	if len(out) == 0 {
		return nil, fs.ErrNotExist
	}
	return out, nil
}

// parseStat reads ppid and pgrp from /proc/<pid>/stat. The command name is in
// parentheses and may contain spaces and parentheses, so the fields are
// counted from the last ')'.
func parseStat(s string) (proc, bool) {
	_, rest, ok := strings.CutLast(s, ")")
	if !ok {
		return proc{}, false
	}
	f := strings.Fields(rest)
	// After ')': state ppid pgrp ...
	if len(f) < 3 {
		return proc{}, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	pgid, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil {
		return proc{}, false
	}
	return proc{ppid: ppid, pgid: pgid}, true
}

// readRSS returns VmRSS of /proc/<pid>/status in bytes; 0 for a kernel thread
// or a process that is gone.
func readRSS(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}
