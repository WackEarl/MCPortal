package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/auth"
)

const provisionedPassword = "provisioned password 123"

// provisionFiles writes a password file and a token file and returns their
// paths with the token.
func provisionFiles(t *testing.T, mode os.FileMode) (operatorFile, tokenFile, token string) {
	t.Helper()
	dir := t.TempDir()
	token, _, _ = auth.NewToken()
	operatorFile = filepath.Join(dir, "operator_password")
	tokenFile = filepath.Join(dir, "alpha_token")
	for path, content := range map[string]string{operatorFile: provisionedPassword + "\n", tokenFile: token + "\n"} {
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	return operatorFile, tokenFile, token
}

func provisionConfig(t *testing.T, tokenFile string) string {
	t.Helper()
	return writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}, "provision": {"bots": {"alpha": {"tokenFile": "`+tokenFile+`"}}}}`)
}

// serve provisions at start: the token of the file works on the first
// request, the password of the file is set, a second start changes nothing
// and none of the two secrets is logged.
func TestServeProvisionsFromFiles(t *testing.T) {
	operatorFile, tokenFile, token := provisionFiles(t, 0o600)
	cfg := provisionConfig(t, tokenFile)
	envs := []string{"MCPORTAL_OPERATOR_PASSWORD_FILE=" + operatorFile}

	cmd, base, _ := startServe(t, cfg, envs...)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"name":"a"`) {
		t.Errorf("/health with the provisioned token = %d %q, want 200 with the servers", resp.StatusCode, body)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	// The operator password of the file is the one of the password page.
	env, err := openCLI(t.Context(), func(k string) string { return map[string]string{"MCPORTAL_DATA": testData(t)}[k] }, false)
	if err != nil {
		t.Fatal(err)
	}
	op, err := env.db.GetOperator(t.Context())
	env.db.Close()
	if err != nil || !auth.CheckPassword(op.PasswordHash, provisionedPassword) {
		t.Fatalf("operator after serve = %v, %v, want the password of the file", op.PasswordHash != "", err)
	}

	out := serveStderr(t, cfg, envs...)
	for _, want := range []string{"operator password already set, skipping", "bot already exists, skipping"} {
		if !strings.Contains(out, want) {
			t.Errorf("second start does not log %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{provisionedPassword, token, token[:12]} {
		if strings.Contains(out, secret) {
			t.Errorf("the start log contains a secret (%d characters):\n%s", len(secret), out)
		}
	}
}

// A secret file that cannot be used stops the start with a message that
// names the file setting and not its content.
func TestServeFailsOnAnUnusableSecretFile(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{"missing": filepath.Join(dir, "none"), "empty": empty} {
		t.Run(name, func(t *testing.T) {
			var errOut bytes.Buffer
			code := run(context.WithoutCancel(t.Context()), []string{"serve"}, strings.NewReader(""), io.Discard, &errOut, envOf(map[string]string{
				"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": filepath.Join(t.TempDir(), "data"), "MCPORTAL_LISTEN": "127.0.0.1:0",
				"MCPORTAL_OPERATOR_PASSWORD_FILE": file,
			}))
			if code != 1 || !strings.Contains(errOut.String(), "provisioning: MCPORTAL_OPERATOR_PASSWORD_FILE") || strings.Contains(errOut.String(), `"msg":"listening"`) {
				t.Errorf("serve with a %s password file = %d, want 1 naming MCPORTAL_OPERATOR_PASSWORD_FILE:\n%s", name, code, errOut.String())
			}
		})
	}
}

func TestValidateChecksProvisioning(t *testing.T) {
	operatorFile, tokenFile, token := provisionFiles(t, 0o600)
	cfg := provisionConfig(t, tokenFile)
	validate := func(env map[string]string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), []string{"validate", "--config", cfg}, strings.NewReader(""), &out, &errOut, envOf(env))
		return code, out.String()
	}
	if code, out := validate(map[string]string{"MCPORTAL_OPERATOR_PASSWORD_FILE": operatorFile}); code != 0 || !strings.Contains(out, "1 servers, 0 warnings") {
		t.Errorf("validate with usable files = %d, want 0 and no warning:\n%s", code, out)
	}

	missing := filepath.Join(t.TempDir(), "none")
	code, out := validate(map[string]string{"MCPORTAL_OPERATOR_PASSWORD_FILE": missing})
	if code != 1 || !strings.Contains(out, "error   provision MCPORTAL_OPERATOR_PASSWORD_FILE: ") || !strings.Contains(out, missing) {
		t.Errorf("validate with a missing password file = %d, want 1 and the file named:\n%s", code, out)
	}

	if err := os.Chmod(tokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = validate(nil)
	if code != 0 || !strings.Contains(out, "warning provision.bots.alpha.tokenFile: secret file "+tokenFile+" is readable by every user (mode 0644)") || !strings.Contains(out, "1 servers, 1 warnings") {
		t.Errorf("validate with a readable token file = %d, want 0 and one warning:\n%s", code, out)
	}
	if strings.Contains(out, token) || strings.Contains(out, token[:12]) {
		t.Errorf("validate output contains the token:\n%s", out)
	}

	if err := os.WriteFile(tokenFile, []byte("not a token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out = validate(nil)
	if code != 1 || !strings.Contains(out, "error   provision provision.bots.alpha.tokenFile: not a valid token") || strings.Contains(out, "not a token") {
		t.Errorf("validate with a malformed token = %d, want 1 without the content:\n%s", code, out)
	}
}

func TestDoctorChecksProvisioning(t *testing.T) {
	operatorFile, tokenFile, token := provisionFiles(t, 0o600)
	cfg := provisionConfig(t, tokenFile)
	doctorOut := func() (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), []string{"doctor"}, strings.NewReader(""), &out, &errOut, envOf(map[string]string{
			"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": filepath.Join(t.TempDir(), "data"), "MCPORTAL_OPERATOR_PASSWORD_FILE": operatorFile,
		}))
		return code, out.String()
	}
	if _, out := doctorOut(); !strings.Contains(out, "ok    provisioning: 2 secret files can be read and are private") {
		t.Errorf("doctor with usable files:\n%s", out)
	}
	if err := os.Chmod(operatorFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, out := doctorOut(); !strings.Contains(out, "warn  provisioning: MCPORTAL_OPERATOR_PASSWORD_FILE: secret file "+operatorFile+" is readable by every user") {
		t.Errorf("doctor with a readable password file:\n%s", out)
	}
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	code, out := doctorOut()
	if code != 1 || !strings.Contains(out, "FAIL  provisioning: provision.bots.alpha.tokenFile: ") {
		t.Errorf("doctor with a missing token file = %d, want 1:\n%s", code, out)
	}
	if strings.Contains(out, token) || strings.Contains(out, provisionedPassword) {
		t.Errorf("doctor output contains a secret:\n%s", out)
	}
}
