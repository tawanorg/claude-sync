package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginRejectsOtherProviders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".claude-sync")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.yaml")
	original := "storage:\n  provider: s3\n  bucket: b\n"
	if err := os.WriteFile(configPath, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := loginCmd()
	cmd.SetArgs(nil)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "only applies to Google Drive") {
		t.Errorf("login error = %v", err)
	}
	if got, _ := os.ReadFile(configPath); string(got) != original {
		t.Errorf("config was modified: %s", got)
	}
}
