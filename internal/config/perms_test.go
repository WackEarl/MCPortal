package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFilePermissionWarning(t *testing.T) {
	child := func(id uint32) *uint32 { return &id }
	for _, tc := range []struct {
		name         string
		mode         os.FileMode
		owner, group uint32
		uid, gid     *uint32
		want         string // part of the warning, "" for none
	}{
		{name: "root 0600", mode: 0o600, uid: child(10001), gid: child(10001)},
		{name: "root 0600 without child ids", mode: 0o600},
		{name: "root 0640 with another group", mode: 0o640, group: 20, uid: child(10001), gid: child(10001)},
		{name: "world readable", mode: 0o644, uid: child(10001), gid: child(10001), want: "readable by every user (mode 0644)"},
		{name: "world readable 0444", mode: 0o444, uid: child(10001), gid: child(10001), want: "readable by every user (mode 0444)"},
		{name: "world readable without child ids", mode: 0o644, want: "readable by every user"},
		{name: "world writable", mode: 0o666, uid: child(10001), gid: child(10001), want: "writable by every user"},
		{name: "owned by the servers' UID", mode: 0o600, owner: 10001, uid: child(10001), gid: child(10001), want: "servers' UID 10001 and is writable"},
		{name: "read-only for the servers' UID", mode: 0o400, owner: 10001, uid: child(10001), gid: child(10001), want: "belongs to the servers' UID 10001 (mode 0400)"},
		{name: "readable by the servers' GID", mode: 0o640, group: 10001, uid: child(10001), gid: child(10001), want: "readable by the servers' GID 10001"},
		{name: "writable by the servers' GID", mode: 0o660, group: 10001, uid: child(10001), gid: child(10001), want: "writable by the servers' GID 10001"},
		{name: "same group but no child ids", mode: 0o640, group: 10001},
		{name: "owner is the servers' UID but the file is not readable for it", mode: 0o000, owner: 10001, uid: child(10001), gid: child(10001)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := filePermissionWarning("/config/mcp.json", tc.mode, tc.owner, tc.group, tc.uid, tc.gid)
			if tc.want == "" {
				if got != "" {
					t.Errorf("filePermissionWarning(mode %04o) = %q, want none", tc.mode, got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("filePermissionWarning(mode %04o) = %q, want it to contain %q", tc.mode, got, tc.want)
			}
			if !strings.Contains(got, "/config/mcp.json") || !strings.Contains(got, "chown root:root and chmod 600") {
				t.Errorf("filePermissionWarning(mode %04o) = %q, want the path and the fix", tc.mode, got)
			}
		})
	}
}

// The real file system: the mode of a file made by the test decides.
func TestFilePermissionWarningOnARealFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := FilePermissionWarning(path, nil, nil); got != "" {
		t.Errorf("FilePermissionWarning(0600) = %q, want none", got)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if got := FilePermissionWarning(path, nil, nil); !strings.Contains(got, "readable by every user (mode 0444)") {
		t.Errorf("FilePermissionWarning(0444) = %q, want the world-readable warning", got)
	}
	// What cannot be checked is not a warning.
	if got := FilePermissionWarning(filepath.Join(t.TempDir(), "missing.json"), nil, nil); got != "" {
		t.Errorf("FilePermissionWarning(missing file) = %q, want none", got)
	}
	if got := FilePermissionWarning(t.TempDir(), nil, nil); got != "" {
		t.Errorf("FilePermissionWarning(directory) = %q, want none", got)
	}
}
