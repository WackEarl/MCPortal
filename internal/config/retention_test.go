package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSettingsAuditRetention(t *testing.T) {
	for v, want := range map[string]int{"": 365, "0": 0, "7": 7, "30": 30, "3650": 3650} {
		s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_AUDIT_RETENTION_DAYS": v}))
		if err != nil || s.AuditRetentionDays != want {
			t.Errorf("MCPORTAL_AUDIT_RETENTION_DAYS=%q: %+v, %v; want %d", v, s, err, want)
		}
	}
	for _, v := range []string{"1", "6", "3651", "-1", "-7", "abc", "30d", "7.5", " ", "99999999999999999999"} {
		_, err := LoadSettings(getenv(map[string]string{"MCPORTAL_AUDIT_RETENTION_DAYS": v}))
		const want = "MCPORTAL_AUDIT_RETENTION_DAYS must be 0 (never delete) or an integer from 7 to 3650"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("MCPORTAL_AUDIT_RETENTION_DAYS=%q: error = %v, want %q", v, err, want)
		}
	}
	f := filepath.Join(t.TempDir(), "days")
	if err := os.WriteFile(f, []byte("90\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSettings(getenv(map[string]string{"MCPORTAL_AUDIT_RETENTION_DAYS_FILE": f})); err != nil || s.AuditRetentionDays != 90 {
		t.Errorf("from a file: %+v, %v; want 90", s, err)
	}
}
