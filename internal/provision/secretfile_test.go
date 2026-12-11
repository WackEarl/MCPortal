package provision

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // WriteFile applies the umask
		t.Fatal(err)
	}
	return path
}

func TestReadSecretFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
		wantErr error
	}{
		{name: "plain", content: "hunter2-hunter2", want: "hunter2-hunter2"},
		{name: "trailing newline", content: "hunter2-hunter2\n", want: "hunter2-hunter2"},
		{name: "trailing CRLF", content: "hunter2-hunter2\r\n", want: "hunter2-hunter2"},
		{name: "inner and trailing spaces stay", content: " a b \n", want: " a b "},
		{name: "empty", content: "", wantErr: ErrEmptySecret},
		{name: "only a newline", content: "\n", wantErr: ErrEmptySecret},
		{name: "only whitespace", content: "  \t \n", wantErr: ErrEmptySecret},
		{name: "two lines", content: "SECRETMARK-one\nSECRETMARK-two\n", wantErr: ErrMultiLine},
		{name: "too large", content: "SECRETMARK" + strings.Repeat("x", maxSecretBytes), wantErr: ErrTooLarge},
		{name: "largest allowed", content: strings.Repeat("x", maxSecretBytes), want: strings.Repeat("x", maxSecretBytes)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := ReadSecretFile(writeFile(t, tt.content, 0o600), nil, nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ReadSecretFile(%s) error = %v, want %v", tt.name, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ReadSecretFile(%s) = %q, want %q", tt.name, got, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "SECRETMARK") {
				t.Errorf("ReadSecretFile(%s) error %q contains the content", tt.name, err)
			}
		})
	}
}

func TestReadSecretFileErrors(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name    string
		path    string
		wantErr error
	}{
		{name: "missing", path: filepath.Join(dir, "none"), wantErr: fs.ErrNotExist},
		{name: "directory", path: dir, wantErr: ErrNotRegular},
		{name: "relative", path: "secret", wantErr: ErrNotAbsolute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := ReadSecretFile(tt.path, nil, nil); !errors.Is(err, tt.wantErr) {
				t.Errorf("ReadSecretFile(%q) error = %v, want %v", tt.path, err, tt.wantErr)
			}
		})
	}
}

func TestReadSecretFileFollowsSymlinks(t *testing.T) {
	target := writeFile(t, "linked-secret-value\n", 0o600)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	got, _, err := ReadSecretFile(link, nil, nil)
	if err != nil || got != "linked-secret-value" {
		t.Errorf("ReadSecretFile(symlink) = %q, %v, want the content of the target", got, err)
	}
}

func TestReadSecretFilePermissionWarning(t *testing.T) {
	const secret = "never-in-a-warning-123"
	tests := []struct {
		name string
		mode os.FileMode
		warn bool
	}{
		{name: "0600", mode: 0o600},
		{name: "0400", mode: 0o400},
		{name: "0640 (group of the owner)", mode: 0o640},
		{name: "0644 readable by every user", mode: 0o644, warn: true},
		{name: "0444 readable by every user", mode: 0o444, warn: true},
		{name: "0604 readable by every user", mode: 0o604, warn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, secret+"\n", tt.mode)
			got, warning, err := ReadSecretFile(path, nil, nil)
			if err != nil || got != secret {
				t.Fatalf("ReadSecretFile(mode %04o) = %q, %v; a warning must not stop the read", tt.mode, got, err)
			}
			if (warning != "") != tt.warn {
				t.Errorf("ReadSecretFile(mode %04o) warning = %q, want a warning: %t", tt.mode, warning, tt.warn)
			}
			if tt.warn && !strings.Contains(warning, path) {
				t.Errorf("warning %q does not name the file", warning)
			}
			if strings.Contains(warning, secret) {
				t.Errorf("warning %q contains the secret", warning)
			}
		})
	}
}

func TestPermissionWarningForServersIDs(t *testing.T) {
	uid, gid := uint32(10001), uint32(10002)
	tests := []struct {
		name         string
		mode         os.FileMode
		owner, group uint32
		want         string // substring of the warning; "" means none
	}{
		{name: "root-owned 0400", mode: 0o400, owner: 0, group: 0},
		{name: "owned by the servers' UID", mode: 0o400, owner: uid, group: 0, want: "servers' UID 10001"},
		{name: "owned by the servers' UID, no read bit", mode: 0o200, owner: uid, group: 0},
		{name: "group of the servers can read", mode: 0o440, owner: 0, group: gid, want: "servers' GID 10002"},
		{name: "group of the servers cannot read", mode: 0o400, owner: 0, group: gid},
		{name: "readable by every user", mode: 0o444, owner: 0, group: 0, want: "readable by every user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := permissionWarning("/run/secrets/x", tt.mode, tt.owner, tt.group, &uid, &gid)
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Errorf("permissionWarning(%04o, uid %d, gid %d) = %q, want it to contain %q", tt.mode, tt.owner, tt.group, got, tt.want)
			}
			if tt.want != "" && !strings.Contains(got, "chmod 400") {
				t.Errorf("permissionWarning(%04o) = %q has no fix hint", tt.mode, got)
			}
		})
	}
	if got := permissionWarning("/x", 0o400, uid, gid, nil, nil); got != "" {
		t.Errorf("permissionWarning without the servers' IDs = %q, want none", got)
	}
}
