package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const fileSecretValue = "FILE-VALUE-5d1e0c-must-never-be-printed"

func secretsDirForTest(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "secrets")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeSecretFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// validate reads the files the way serve does: it names the one that cannot be
// used, warns about one that others can read, and prints no content.
func TestValidateChecksSecretFiles(t *testing.T) {
	dir := secretsDirForTest(t)
	good := filepath.Join(dir, "good")
	open := filepath.Join(dir, "open")
	writeSecretFile(t, good, fileSecretValue+"\n", 0o600)
	writeSecretFile(t, open, fileSecretValue, 0o644)
	path := writeConfig(t, fmt.Sprintf(`{"mcpServers": {
		"good": {"command": "x", "env": {"T": "${file:%s}"}},
		"open": {"command": "x", "env": {"T": "${file:%s}"}},
		"gone": {"command": "x", "env": {"T": "${file:%s}"}},
		"arg": {"command": "x", "args": ["${file:%s}"]}}}`, good, open, filepath.Join(dir, "gone"), good))

	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(map[string]string{"MCPORTAL_SECRETS_DIR": dir}))
	if code != 1 {
		t.Errorf("validate = %d, want 1 (two servers cannot run)\n%s", code, out.String())
	}
	for _, want := range []string{
		"ok      good (stdio)",
		"ok      open (stdio)",
		"error   gone: env.T: file secret " + `"` + filepath.Join(dir, "gone") + `"` + ": the file does not exist",
		"error   arg: args: a ${file:...} reference is not allowed in this field",
		"warning secret file " + open + " is readable by every user (mode 0644)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("validate output does not contain %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String()+errOut.String(), fileSecretValue) {
		t.Errorf("validate printed the content of a secret file:\n%s%s", out.String(), errOut.String())
	}

	// The default directory is /secrets.
	out.Reset()
	code = run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(nil))
	if code != 1 || !strings.Contains(out.String(), "must be below the secrets directory /secrets") {
		t.Errorf("validate without the setting = %d:\n%s", code, out.String())
	}
	// A directory that is not absolute is refused with the name of the setting.
	errOut.Reset()
	if code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(map[string]string{"MCPORTAL_SECRETS_DIR": "secrets"})); code != 2 || !strings.Contains(errOut.String(), "MCPORTAL_SECRETS_DIR") {
		t.Errorf("validate with a relative directory = %d: %s", code, errOut.String())
	}
}

// serveRecords starts serve and returns the log records as they come.
func serveRecords(t *testing.T, cfgPath string, extraEnv ...string) <-chan map[string]any {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"MCPORTAL_TEST_AS_MAIN=1", "MCPORTAL_TEST_ARGS=serve",
		"MCPORTAL_CONFIG="+cfgPath, "MCPORTAL_DATA="+testData(t),
		"MCPORTAL_LISTEN=127.0.0.1:0")
	cmd.Env = append(cmd.Env, extraEnv...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	out := make(chan map[string]any, 256)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			rec := map[string]any{"raw": sc.Text()}
			var parsed map[string]any
			if json.Unmarshal(sc.Bytes(), &parsed) == nil {
				parsed["raw"] = sc.Text()
				rec = parsed
			}
			out <- rec
		}
	}()
	return out
}

// The whole way: a secret file is replaced while serve runs, and the next
// reload restarts the server that uses it, and only that one. No log line has
// a value.
func TestServeReloadsASecretFile(t *testing.T) {
	dir := secretsDirForTest(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	writeSecretFile(t, a, fileSecretValue+"-1\n", 0o600)
	writeSecretFile(t, b, fileSecretValue+"-b\n", 0o600)
	cfg := writeConfig(t, fmt.Sprintf(`{"mcpServers": {
		"uses-a": {"command": "x", "env": {"T": "${file:%s}"}},
		"uses-b": {"command": "x", "env": {"T": "${file:%s}"}}}}`, a, b))
	records := serveRecords(t, cfg, "MCPORTAL_SECRETS_DIR="+dir)

	var lines []string
	deadline := time.After(60 * time.Second)
	wait := func(match func(map[string]any) bool) bool {
		t.Helper()
		for {
			select {
			case rec, ok := <-records:
				if !ok {
					return false
				}
				lines = append(lines, rec["raw"].(string))
				if match(rec) {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}
	if !wait(func(r map[string]any) bool { return r["msg"] == "listening" }) {
		t.Fatalf("serve did not start:\n%s", strings.Join(lines, "\n"))
	}
	// Replaced the way it should be: next to it, then renamed over it.
	tmp := filepath.Join(dir, "a.tmp")
	writeSecretFile(t, tmp, fileSecretValue+"-2\n", 0o600)
	if err := os.Rename(tmp, a); err != nil {
		t.Fatal(err)
	}
	var changed []string
	if !wait(func(r map[string]any) bool {
		if r["msg"] == "config change" {
			changed = append(changed, fmt.Sprint(r["server"], " ", r["change"], " ", r["fields"]))
			return true
		}
		return false
	}) {
		t.Fatalf("no reload after the secret was replaced:\n%s", strings.Join(lines, "\n"))
	}
	// Give a second change (of the other server) the time to show up.
	time.Sleep(2500 * time.Millisecond)
	for drained := false; !drained; {
		select {
		case rec, ok := <-records:
			if !ok {
				drained = true
				break
			}
			lines = append(lines, rec["raw"].(string))
			if rec["msg"] == "config change" {
				changed = append(changed, fmt.Sprint(rec["server"], " ", rec["change"], " ", rec["fields"]))
			}
		default:
			drained = true
		}
	}
	if want := []string{"uses-a restart [env]"}; !slices.Equal(changed, want) {
		t.Errorf("config changes = %q, want %q", changed, want)
	}
	if all := strings.Join(lines, "\n"); strings.Contains(all, fileSecretValue) {
		t.Errorf("the log has the content of a secret file:\n%s", all)
	}
}
