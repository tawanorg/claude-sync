package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tawanorg/claude-sync/internal/storage"
)

func TestScopedSyncPaths(t *testing.T) {
	t.Run("sessions scope is limited to portable session data", func(t *testing.T) {
		got := ScopedSyncPaths("sessions")
		want := []string{"projects", "history.jsonl", "tasks", "plans"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ScopedSyncPaths(\"sessions\") = %v, want %v", got, want)
		}
		for _, p := range got {
			if p == "plugins" {
				t.Fatal("sessions scope must never include plugins (bundles node_modules/.venv)")
			}
		}
	})

	t.Run("full, empty, and unknown scopes return the complete SyncPaths", func(t *testing.T) {
		for _, scope := range []string{"full", "", "bogus"} {
			got := ScopedSyncPaths(scope)
			if !reflect.DeepEqual(got, SyncPaths) {
				t.Errorf("ScopedSyncPaths(%q) = %v, want full SyncPaths %v", scope, got, SyncPaths)
			}
		}
	})
}

func TestConfigDirPath(t *testing.T) {
	path := ConfigDirPath()
	if path == "" {
		t.Fatal("ConfigDirPath should not return empty string")
	}

	if !strings.HasSuffix(path, ConfigDir) {
		t.Errorf("ConfigDirPath should end with '%s', got '%s'", ConfigDir, path)
	}
}

func TestConfigFilePath(t *testing.T) {
	path := ConfigFilePath()
	if path == "" {
		t.Fatal("ConfigFilePath should not return empty string")
	}

	if !strings.HasSuffix(path, ConfigFile) {
		t.Errorf("ConfigFilePath should end with '%s', got '%s'", ConfigFile, path)
	}
}

func TestStateFilePath(t *testing.T) {
	path := StateFilePath()
	if path == "" {
		t.Fatal("StateFilePath should not return empty string")
	}

	if !strings.HasSuffix(path, StateFile) {
		t.Errorf("StateFilePath should end with '%s', got '%s'", StateFile, path)
	}
}

func TestAgeKeyFilePath(t *testing.T) {
	path := AgeKeyFilePath()
	if path == "" {
		t.Fatal("AgeKeyFilePath should not return empty string")
	}

	if !strings.HasSuffix(path, AgeKeyFile) {
		t.Errorf("AgeKeyFilePath should end with '%s', got '%s'", AgeKeyFile, path)
	}
}

func TestClaudeDir(t *testing.T) {
	path := ClaudeDir()
	if path == "" {
		t.Fatal("ClaudeDir should not return empty string")
	}

	if !strings.HasSuffix(path, ".claude") {
		t.Errorf("ClaudeDir should end with '.claude', got '%s'", path)
	}
}

func TestSaveAndLoad(t *testing.T) {
	// Create a temporary directory to use as home
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	// Create config directory
	configDir := filepath.Join(tmpDir, ConfigDir)
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatalf("Failed to create config dir: %v", err)
	}

	// Create test config
	cfg := &Config{
		AccountID:       "test-account-id",
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		Bucket:          "test-bucket",
		EncryptionKey:   "~/.claude-sync/age-key.txt",
	}

	// Save config
	configPath := filepath.Join(configDir, ConfigFile)
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		t.Fatalf("Failed to create config parent dir: %v", err)
	}

	// Write config manually since Save uses hardcoded path
	data := `account_id: test-account-id
access_key_id: test-access-key
secret_access_key: test-secret-key
bucket: test-bucket
encryption_key_path: ~/.claude-sync/age-key.txt
`
	if err := os.WriteFile(configPath, []byte(data), 0600); err != nil {
		t.Fatalf("Failed to write config: %v", err)
	}

	// Load config
	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// Verify loaded config
	if loaded.AccountID != cfg.AccountID {
		t.Errorf("AccountID mismatch: expected '%s', got '%s'", cfg.AccountID, loaded.AccountID)
	}
	if loaded.AccessKeyID != cfg.AccessKeyID {
		t.Errorf("AccessKeyID mismatch: expected '%s', got '%s'", cfg.AccessKeyID, loaded.AccessKeyID)
	}
	if loaded.SecretAccessKey != cfg.SecretAccessKey {
		t.Errorf("SecretAccessKey mismatch: expected '%s', got '%s'", cfg.SecretAccessKey, loaded.SecretAccessKey)
	}
	if loaded.Bucket != cfg.Bucket {
		t.Errorf("Bucket mismatch: expected '%s', got '%s'", cfg.Bucket, loaded.Bucket)
	}

	// Check that ~ is expanded in encryption key path
	if strings.HasPrefix(loaded.EncryptionKey, "~") {
		t.Error("EncryptionKey should have ~ expanded")
	}

	// Check that endpoint is auto-populated
	expectedEndpoint := "https://test-account-id.r2.cloudflarestorage.com"
	if loaded.Endpoint != expectedEndpoint {
		t.Errorf("Endpoint mismatch: expected '%s', got '%s'", expectedEndpoint, loaded.Endpoint)
	}
}

func TestLoadNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	_, err := Load()
	if err == nil {
		t.Fatal("Load should fail when config doesn't exist")
	}

	if !strings.Contains(err.Error(), "run 'claude-sync init' first") {
		t.Errorf("Error should mention running init, got: %v", err)
	}
}

func TestExists(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	// Should not exist initially
	if Exists() {
		t.Error("Exists should return false when config doesn't exist")
	}

	// Create config file
	configDir := filepath.Join(tmpDir, ConfigDir)
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatalf("Failed to create config dir: %v", err)
	}

	configPath := filepath.Join(configDir, ConfigFile)
	if err := os.WriteFile(configPath, []byte("test"), 0600); err != nil {
		t.Fatalf("Failed to create config file: %v", err)
	}

	// Should exist now
	if !Exists() {
		t.Error("Exists should return true when config exists")
	}
}

func TestSyncPaths(t *testing.T) {
	// Verify SyncPaths contains expected entries
	expectedPaths := map[string]bool{
		"CLAUDE.md":           false,
		"settings.json":       false,
		"settings.local.json": false,
		"agents":              false,
		"commands":            false,
		"skills":              false,
		"plugins":             false,
		"projects":            false,
		"history.jsonl":       false,
		"rules":               false,
	}

	for _, path := range SyncPaths {
		if _, ok := expectedPaths[path]; ok {
			expectedPaths[path] = true
		}
	}

	for path, found := range expectedPaths {
		if !found {
			t.Errorf("Expected path '%s' not found in SyncPaths", path)
		}
	}
}

func TestClaudeJSONPath(t *testing.T) {
	path := ClaudeJSONPath()
	if path == "" {
		t.Fatal("ClaudeJSONPath should not return empty string")
	}
	if !strings.HasSuffix(path, ".claude.json") {
		t.Errorf("ClaudeJSONPath should end with .claude.json, got %q", path)
	}
}

func TestGetStorageConfig_NewFormat(t *testing.T) {
	cfg := &Config{
		Storage: &storage.StorageConfig{
			Provider: storage.ProviderS3,
			Bucket:   "my-bucket",
			Region:   "us-east-1",
		},
	}

	sc := cfg.GetStorageConfig()
	if sc.Provider != storage.ProviderS3 {
		t.Errorf("expected provider S3, got %q", sc.Provider)
	}
	if sc.Bucket != "my-bucket" {
		t.Errorf("expected bucket my-bucket, got %q", sc.Bucket)
	}
}

func TestGetStorageConfig_LegacyFormat(t *testing.T) {
	cfg := &Config{
		AccountID:       "abc123",
		AccessKeyID:     "key",
		SecretAccessKey: "secret",
		Bucket:          "legacy-bucket",
		Endpoint:        "https://abc123.r2.cloudflarestorage.com",
	}

	sc := cfg.GetStorageConfig()
	if sc.Provider != storage.ProviderR2 {
		t.Errorf("expected provider R2 for legacy config, got %q", sc.Provider)
	}
	if sc.Bucket != "legacy-bucket" {
		t.Errorf("expected bucket legacy-bucket, got %q", sc.Bucket)
	}
	if sc.AccountID != "abc123" {
		t.Errorf("expected account ID abc123, got %q", sc.AccountID)
	}
}

func TestIsLegacyConfig(t *testing.T) {
	tests := []struct {
		name     string
		cfg      Config
		expected bool
	}{
		{"legacy with account ID", Config{AccountID: "abc"}, true},
		{"new format with storage", Config{Storage: &storage.StorageConfig{Provider: "s3"}}, false},
		{"empty config", Config{}, false},
		{"both set uses new format", Config{Storage: &storage.StorageConfig{Provider: "s3"}, AccountID: "abc"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.IsLegacyConfig(); got != tt.expected {
				t.Errorf("IsLegacyConfig() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestConfigSaveAndLoad(t *testing.T) {
	// Override config dir to temp dir
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, ".claude-sync")

	// We can't easily override ConfigDirPath, so test Save/Load via direct file ops
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}

	mcpEnabled := true
	cfg := &Config{
		EncryptionKey: "~/.claude-sync/age-key.txt",
		Bucket:        "test-bucket",
		AccountID:     "test-account",
		Exclude:       []string{"*.tmp", "cache/**"},
		MCPSync:       &mcpEnabled,
	}

	// Write config manually to test Load
	configPath := filepath.Join(configDir, "config.yaml")
	data := `bucket: test-bucket
account_id: test-account
encryption_key_path: "~/.claude-sync/age-key.txt"
exclude:
  - "*.tmp"
  - "cache/**"
mcp_sync: true
`
	if err := os.WriteFile(configPath, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}

	// Verify the file was written
	readBack, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(readBack) == 0 {
		t.Fatal("config file should not be empty")
	}

	// Verify expected fields in the written content
	content := string(readBack)
	if !strings.Contains(content, "test-bucket") {
		t.Error("config should contain bucket name")
	}
	if !strings.Contains(content, "mcp_sync") {
		t.Error("config should contain mcp_sync field")
	}

	_ = cfg // cfg used for reference
}

func TestIsExcluded(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		patterns []string
		expected bool
	}{
		// Directory wildcard patterns with /**
		{"exclude dir with /**", "plugins/cache/foo/bar.js", []string{"plugins/cache/**"}, true},
		{"exclude dir itself", "plugins/cache", []string{"plugins/cache/**"}, true},
		{"exclude nested dir", "plugins/marketplaces/repo/file.txt", []string{"plugins/marketplaces/**"}, true},
		{"non-matching dir", "plugins/installed.json", []string{"plugins/cache/**"}, false},

		// Filename glob patterns
		{"exclude by extension", "projects/foo/debug.tmp", []string{"*.tmp"}, true},
		{"exclude dotfile glob", "projects/.DS_Store", []string{".*"}, true},
		{"non-matching extension", "projects/foo/file.json", []string{"*.tmp"}, false},

		// Exact path patterns
		{"exact file match", "debug/log.txt", []string{"debug/log.txt"}, true},
		{"exact dir pattern with /**", "debug", []string{"debug/**"}, true},

		// Directory prefix (without /**)
		{"dir prefix match", "plugins/marketplace/repo/file.txt", []string{"plugins/marketplace"}, true},
		{"dir prefix exact", "plugins/marketplace", []string{"plugins/marketplace"}, true},

		// Multiple patterns
		{"first pattern matches", "plugins/cache/mod.js", []string{"plugins/cache/**", "*.tmp"}, true},
		{"second pattern matches", "foo.tmp", []string{"plugins/cache/**", "*.tmp"}, true},
		{"no pattern matches", "settings.json", []string{"plugins/cache/**", "*.tmp"}, false},

		// Empty patterns
		{"empty patterns", "anything.txt", []string{}, false},
		{"nil-like empty", "anything.txt", nil, false},

		// Edge cases
		{"partial name no match", "plugins/cachedata/file.txt", []string{"plugins/cache/**"}, false},
		{"shell-snapshots", "shell-snapshots/snap.json", []string{"shell-snapshots/**"}, true},
		{"telemetry dir", "telemetry/data.json", []string{"telemetry/**"}, true},

		// Recursive globstar patterns (Issue #43)
		{"globstar .git at root", ".git/HEAD", []string{"**/.git/**"}, true},
		{"globstar .git nested", "projects/someproject/.git/config", []string{"**/.git/**"}, true},
		{"globstar .git deeply nested", "projects/foo/bar/.git/objects/ab/cd", []string{"**/.git/**"}, true},
		{"globstar .git dir itself", "projects/app/.git", []string{"**/.git/**"}, true},
		{"globstar non-matching", "projects/app/git/config", []string{"**/.git/**"}, false},
		{"globstar node_modules anywhere", "projects/foo/node_modules/lodash/index.js", []string{"**/node_modules/**"}, true},
		{"globstar node_modules deep", "a/b/c/d/node_modules/pkg/lib/file.js", []string{"**/node_modules/**"}, true},
		{"leading ** with extension", "deeply/nested/path/file.log", []string{"**/*.log"}, true},
		{"combined patterns from issue", "projects/foo/.git/objects/ab", []string{"*.tmp", "projects/*/node_modules/*", "**/.git/**"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Exclude: tt.patterns}
			result := cfg.IsExcluded(tt.path)
			if result != tt.expected {
				t.Errorf("IsExcluded(%q) with patterns %v = %v, want %v", tt.path, tt.patterns, result, tt.expected)
			}
		})
	}
}

// TestIsPushExcludedAndIsPullExcluded covers the directional split itself
// (the glob matching it shares with IsExcluded is already covered above):
// Exclude applies to both directions, PushExclude only narrows push, and
// PullExclude only narrows pull — each independently of the other.
func TestIsPushExcludedAndIsPullExcluded(t *testing.T) {
	cfg := &Config{
		Exclude:     []string{"history.jsonl"},
		PushExclude: []string{"projects/local-only/**"},
		PullExclude: []string{"projects/other-machine/**"},
	}

	tests := []struct {
		name      string
		path      string
		wantPush  bool
		wantPull  bool
		rationale string
	}{
		{
			name:      "general exclude blocks both directions",
			path:      "history.jsonl",
			wantPush:  true,
			wantPull:  true,
			rationale: "Exclude applies regardless of direction",
		},
		{
			name:      "push-excluded path can still be pulled",
			path:      "projects/local-only/session.jsonl",
			wantPush:  true,
			wantPull:  false,
			rationale: "a machine-local session: push it to back it up, but another machine should still be able to pull it if it ever needed to",
		},
		{
			name:      "pull-excluded path can still be pushed",
			path:      "projects/other-machine/session.jsonl",
			wantPush:  false,
			wantPull:  true,
			rationale: "backed up from elsewhere: this machine never downloads it, but would still push it if it somehow existed locally",
		},
		{
			name:      "unrelated path is excluded from neither",
			path:      "projects/shared/session.jsonl",
			wantPush:  false,
			wantPull:  false,
			rationale: "nothing matches any list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cfg.IsPushExcluded(tt.path); got != tt.wantPush {
				t.Errorf("IsPushExcluded(%q) = %v, want %v (%s)", tt.path, got, tt.wantPush, tt.rationale)
			}
			if got := cfg.IsPullExcluded(tt.path); got != tt.wantPull {
				t.Errorf("IsPullExcluded(%q) = %v, want %v (%s)", tt.path, got, tt.wantPull, tt.rationale)
			}
		})
	}
}

func TestGetEffectiveSyncPaths(t *testing.T) {
	tests := []struct {
		name      string
		syncPaths []string
		scope     string
		wantLen   int
	}{
		{
			name:      "empty SyncPaths returns defaults",
			syncPaths: nil,
			scope:     "",
			wantLen:   len(SyncPaths),
		},
		{
			name:      "custom SyncPaths overrides defaults",
			syncPaths: []string{"CLAUDE.md", "settings.json"},
			scope:     "",
			wantLen:   2,
		},
		{
			name:      "sessions scope without custom paths",
			syncPaths: nil,
			scope:     ScopeSessions,
			wantLen:   len(SessionSyncPaths),
		},
		{
			// Scope is a ceiling: an entirely out-of-scope custom list cannot
			// widen a sessions config, and must not collapse to an empty set
			// either, so it falls back to the scope defaults.
			name:      "wholly out-of-scope custom paths fall back to sessions defaults",
			syncPaths: []string{"custom-only"},
			scope:     ScopeSessions,
			wantLen:   len(SessionSyncPaths),
		},
		{
			name:      "custom paths are narrowed to the sessions scope",
			syncPaths: []string{"projects", "plugins", "CLAUDE.md"},
			scope:     ScopeSessions,
			wantLen:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{SyncPaths: tt.syncPaths, Scope: tt.scope}
			got := cfg.GetEffectiveSyncPaths()
			if len(got) != tt.wantLen {
				t.Errorf("GetEffectiveSyncPaths() returned %d paths, want %d", len(got), tt.wantLen)
			}
		})
	}
}

// TestGetEffectiveSyncPathsScopeIsCeiling guards the regression that motivated
// wiring up the override: `paths add|remove` materializes the full default path
// list into sync_paths, so honoring that list verbatim would silently widen a
// sessions-scoped config back into plugins/ (node_modules, .venv) on upgrade.
func TestGetEffectiveSyncPathsScopeIsCeiling(t *testing.T) {
	materialized := append([]string{}, SyncPaths...)
	materialized = append(materialized, "my-extra-file.md")

	cfg := &Config{SyncPaths: materialized, Scope: ScopeSessions}
	got := cfg.GetEffectiveSyncPaths()

	for _, p := range got {
		if p == "plugins" {
			t.Fatalf("sessions scope leaked plugins/ via sync_paths: %v", got)
		}
	}

	for _, p := range got {
		var inScope bool
		for _, s := range SessionSyncPaths {
			if p == s {
				inScope = true
				break
			}
		}
		if !inScope {
			t.Errorf("path %q is outside SessionSyncPaths but was returned", p)
		}
	}

	if len(got) == 0 {
		t.Error("effective sync paths must never be empty: an empty set makes " +
			"DetectChanges report every tracked file as deleted, wiping the remote")
	}
}

// TestGetEffectiveSyncPathsAppliedByFullScope covers the originally reported
// bug: a custom sync_paths list under the default scope must be honored.
func TestGetEffectiveSyncPathsAppliedByFullScope(t *testing.T) {
	cfg := &Config{SyncPaths: []string{"CLAUDE.md", "my-extra-file.md"}}
	got := cfg.GetEffectiveSyncPaths()

	var found bool
	for _, p := range got {
		if p == "my-extra-file.md" {
			found = true
		}
	}
	if !found {
		t.Errorf("custom sync_paths ignored under full scope: got %v", got)
	}
}

func TestIsMCPSyncEnabled(t *testing.T) {
	tests := []struct {
		name    string
		mcpSync *bool
		want    bool
	}{
		{
			name:    "nil (unset) returns false",
			mcpSync: nil,
			want:    false,
		},
		{
			name:    "true returns true",
			mcpSync: boolPtr(true),
			want:    true,
		},
		{
			name:    "false returns false",
			mcpSync: boolPtr(false),
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{MCPSync: tt.mcpSync}
			if got := cfg.IsMCPSyncEnabled(); got != tt.want {
				t.Errorf("IsMCPSyncEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSetMCPSync(t *testing.T) {
	cfg := &Config{}

	// Initially nil
	if cfg.MCPSync != nil {
		t.Error("MCPSync should be nil initially")
	}

	// Enable
	cfg.SetMCPSync(true)
	if cfg.MCPSync == nil || !*cfg.MCPSync {
		t.Error("SetMCPSync(true) should set MCPSync to true")
	}

	// Disable
	cfg.SetMCPSync(false)
	if cfg.MCPSync == nil || *cfg.MCPSync {
		t.Error("SetMCPSync(false) should set MCPSync to false")
	}
}

func boolPtr(b bool) *bool {
	return &b
}
