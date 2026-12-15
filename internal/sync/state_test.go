package sync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewState(t *testing.T) {
	state := NewState()

	if state == nil {
		t.Fatal("NewState returned nil")
	}

	if state.Files == nil {
		t.Error("Files map should be initialized")
	}

	if state.DeviceID == "" {
		t.Error("DeviceID should be set to hostname")
	}
}

func TestStateUpdateFile(t *testing.T) {
	state := NewState()

	// Create a temporary file to get real FileInfo
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(tmpFile, []byte("test content"), 0644); err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}

	info, err := os.Stat(tmpFile)
	if err != nil {
		t.Fatalf("Failed to stat temp file: %v", err)
	}

	hash := "abc123hash"
	state.UpdateFile("test.txt", info, hash)

	file := state.GetFile("test.txt")
	if file == nil {
		t.Fatal("GetFile returned nil after UpdateFile")
	}

	if file.Path != "test.txt" {
		t.Errorf("Expected path 'test.txt', got '%s'", file.Path)
	}

	if file.Hash != hash {
		t.Errorf("Expected hash '%s', got '%s'", hash, file.Hash)
	}

	if file.Size != info.Size() {
		t.Errorf("Expected size %d, got %d", info.Size(), file.Size)
	}
}

func TestStateMarkUploaded(t *testing.T) {
	state := NewState()

	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(tmpFile, []byte("test"), 0644); err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}

	info, _ := os.Stat(tmpFile)
	state.UpdateFile("test.txt", info, "hash123")

	before := time.Now()
	state.MarkUploaded("test.txt")
	after := time.Now()

	file := state.GetFile("test.txt")
	if file.Uploaded.Before(before) || file.Uploaded.After(after) {
		t.Error("Uploaded time should be between before and after")
	}
}

func TestStateRemoveFile(t *testing.T) {
	state := NewState()

	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(tmpFile, []byte("test"), 0644); err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}

	info, _ := os.Stat(tmpFile)
	state.UpdateFile("test.txt", info, "hash123")

	if state.GetFile("test.txt") == nil {
		t.Fatal("File should exist before removal")
	}

	state.RemoveFile("test.txt")

	if state.GetFile("test.txt") != nil {
		t.Error("File should be nil after removal")
	}
}

func TestHashFile(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")

	content := []byte("Hello, World!")
	if err := os.WriteFile(tmpFile, content, 0644); err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}

	hash1, err := HashFile(tmpFile)
	if err != nil {
		t.Fatalf("HashFile failed: %v", err)
	}

	if hash1 == "" {
		t.Error("Hash should not be empty")
	}

	// Same content should produce same hash
	hash2, err := HashFile(tmpFile)
	if err != nil {
		t.Fatalf("HashFile failed on second call: %v", err)
	}

	if hash1 != hash2 {
		t.Error("Same file should produce same hash")
	}

	// Different content should produce different hash
	if err := os.WriteFile(tmpFile, []byte("Different content"), 0644); err != nil {
		t.Fatalf("Failed to update temp file: %v", err)
	}

	hash3, err := HashFile(tmpFile)
	if err != nil {
		t.Fatalf("HashFile failed on third call: %v", err)
	}

	if hash1 == hash3 {
		t.Error("Different content should produce different hash")
	}
}

func TestGetLocalFiles(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a directory structure similar to .claude
	dirs := []string{"agents", "skills", "plugins"}
	files := map[string]string{
		"CLAUDE.md":          "# Claude MD",
		"settings.json":      "{}",
		"agents/agent1.json": `{"name": "agent1"}`,
		"skills/skill1.md":   "# Skill 1",
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755); err != nil {
			t.Fatalf("Failed to create dir %s: %v", dir, err)
		}
	}

	for path, content := range files {
		fullPath := filepath.Join(tmpDir, path)
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to create file %s: %v", path, err)
		}
	}

	// Test GetLocalFiles with specific sync paths
	syncPaths := []string{"CLAUDE.md", "settings.json", "agents", "skills"}
	localFiles, err := GetLocalFiles(tmpDir, syncPaths)
	if err != nil {
		t.Fatalf("GetLocalFiles failed: %v", err)
	}

	// Check that all expected files are found
	expectedFiles := []string{"CLAUDE.md", "settings.json", "agents/agent1.json", "skills/skill1.md"}
	for _, expected := range expectedFiles {
		if _, ok := localFiles[expected]; !ok {
			t.Errorf("Expected file '%s' not found in localFiles", expected)
		}
	}

	// Check that plugins directory (empty) is not included
	for path := range localFiles {
		if strings.HasPrefix(path, "plugins") {
			t.Errorf("Empty plugins directory should not have files, but found: %s", path)
		}
	}
}

func TestDetectChanges(t *testing.T) {
	tmpDir := t.TempDir()
	state := NewState()

	// Create initial files
	files := map[string]string{
		"file1.txt": "content1",
		"file2.txt": "content2",
	}

	for name, content := range files {
		path := filepath.Join(tmpDir, name)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to create file %s: %v", name, err)
		}
	}

	// First detection - all files should be "add"
	changes, err := state.DetectChanges(tmpDir, []string{"file1.txt", "file2.txt"})
	if err != nil {
		t.Fatalf("DetectChanges failed: %v", err)
	}

	if len(changes) != 2 {
		t.Errorf("Expected 2 changes, got %d", len(changes))
	}

	for _, change := range changes {
		if change.Action != "add" {
			t.Errorf("Expected action 'add' for new file, got '%s'", change.Action)
		}
	}

	// Simulate syncing by adding files to state
	for _, change := range changes {
		info, _ := os.Stat(filepath.Join(tmpDir, change.Path))
		state.UpdateFile(change.Path, info, change.LocalHash)
	}

	// Second detection - no changes expected
	changes, err = state.DetectChanges(tmpDir, []string{"file1.txt", "file2.txt"})
	if err != nil {
		t.Fatalf("DetectChanges failed: %v", err)
	}

	if len(changes) != 0 {
		t.Errorf("Expected 0 changes after sync, got %d", len(changes))
	}

	// Modify a file
	if err := os.WriteFile(filepath.Join(tmpDir, "file1.txt"), []byte("modified content"), 0644); err != nil {
		t.Fatalf("Failed to modify file: %v", err)
	}

	changes, err = state.DetectChanges(tmpDir, []string{"file1.txt", "file2.txt"})
	if err != nil {
		t.Fatalf("DetectChanges failed: %v", err)
	}

	if len(changes) != 1 {
		t.Errorf("Expected 1 change after modification, got %d", len(changes))
	}

	if len(changes) > 0 && changes[0].Action != "modify" {
		t.Errorf("Expected action 'modify', got '%s'", changes[0].Action)
	}

	// Update state with modified file
	for _, change := range changes {
		info, _ := os.Stat(filepath.Join(tmpDir, change.Path))
		state.UpdateFile(change.Path, info, change.LocalHash)
	}

	// Delete a file
	if err := os.Remove(filepath.Join(tmpDir, "file2.txt")); err != nil {
		t.Fatalf("Failed to delete file: %v", err)
	}

	changes, err = state.DetectChanges(tmpDir, []string{"file1.txt", "file2.txt"})
	if err != nil {
		t.Fatalf("DetectChanges failed: %v", err)
	}

	if len(changes) != 1 {
		t.Errorf("Expected 1 change after deletion, got %d", len(changes))
	}

	if len(changes) > 0 && changes[0].Action != "delete" {
		t.Errorf("Expected action 'delete', got '%s'", changes[0].Action)
	}
}

func TestGetLocalFilesWithExclude(t *testing.T) {
	tmpDir := t.TempDir()

	// Create directory structure mimicking ~/.claude
	dirs := []string{
		"plugins/cache/thedotmack/claude-mem",
		"plugins/marketplaces/repo",
		"projects/myproject",
		"agents",
		"debug",
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755); err != nil {
			t.Fatalf("Failed to create dir %s: %v", dir, err)
		}
	}

	fileContents := map[string]string{
		"CLAUDE.md":                      "# Claude",
		"settings.json":                  "{}",
		"plugins/installed_plugins.json": "{}",
		"plugins/cache/thedotmack/claude-mem/index.js": "module.exports = {}",
		"plugins/marketplaces/repo/package.json":       `{"name": "repo"}`,
		"projects/myproject/memory.md":                 "# Memory",
		"agents/seo.md":                                "# SEO Agent",
		"debug/log.txt":                                "debug output",
	}

	for path, content := range fileContents {
		if err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644); err != nil {
			t.Fatalf("Failed to create file %s: %v", path, err)
		}
	}

	syncPaths := []string{"CLAUDE.md", "settings.json", "plugins", "projects", "agents", "debug"}

	// Without exclude — all files found
	allFiles, err := GetLocalFiles(tmpDir, syncPaths)
	if err != nil {
		t.Fatalf("GetLocalFiles failed: %v", err)
	}
	if len(allFiles) != len(fileContents) {
		t.Errorf("Expected %d files without exclude, got %d", len(fileContents), len(allFiles))
	}

	// With exclude — plugin cache, marketplaces, and debug excluded
	excludeFn := func(relPath string) bool {
		patterns := []string{"plugins/cache", "plugins/marketplaces", "debug"}
		for _, p := range patterns {
			if relPath == p || strings.HasPrefix(relPath, p+"/") {
				return true
			}
		}
		return false
	}
	filteredFiles, err := GetLocalFiles(tmpDir, syncPaths, excludeFn)
	if err != nil {
		t.Fatalf("GetLocalFiles with exclude failed: %v", err)
	}

	// Should include: CLAUDE.md, settings.json, installed_plugins.json, memory.md, seo.md
	expectedIncluded := []string{
		"CLAUDE.md", "settings.json", "plugins/installed_plugins.json",
		"projects/myproject/memory.md", "agents/seo.md",
	}
	for _, f := range expectedIncluded {
		if _, ok := filteredFiles[f]; !ok {
			t.Errorf("Expected file %q to be included after filtering", f)
		}
	}

	// Should exclude: cache, marketplaces, debug
	expectedExcluded := []string{
		"plugins/cache/thedotmack/claude-mem/index.js",
		"plugins/marketplaces/repo/package.json",
		"debug/log.txt",
	}
	for _, f := range expectedExcluded {
		if _, ok := filteredFiles[f]; ok {
			t.Errorf("Expected file %q to be excluded after filtering, but it was included", f)
		}
	}

	if len(filteredFiles) != len(expectedIncluded) {
		t.Errorf("Expected %d files after exclude, got %d", len(expectedIncluded), len(filteredFiles))
	}
}

func TestDetectChangesWithExclude(t *testing.T) {
	tmpDir := t.TempDir()
	state := NewState()

	// Create files including some that should be excluded
	if err := os.MkdirAll(filepath.Join(tmpDir, "plugins/cache"), 0755); err != nil {
		t.Fatalf("Failed to create dir: %v", err)
	}
	files := map[string]string{
		"settings.json":         "{}",
		"plugins/cache/big.dat": "lots of data",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte(content), 0644); err != nil {
			t.Fatalf("Failed to create file %s: %v", name, err)
		}
	}

	// Detect changes with exclude
	excludeFn := func(relPath string) bool {
		return relPath == "plugins/cache" || strings.HasPrefix(relPath, "plugins/cache/")
	}
	changes, err := state.DetectChanges(tmpDir, []string{"settings.json", "plugins"}, excludeFn)
	if err != nil {
		t.Fatalf("DetectChanges with exclude failed: %v", err)
	}

	// Only settings.json should be detected
	if len(changes) != 1 {
		t.Errorf("Expected 1 change (settings.json only), got %d", len(changes))
		for _, c := range changes {
			t.Logf("  change: %s (%s)", c.Path, c.Action)
		}
	}
	if len(changes) == 1 && changes[0].Path != "settings.json" {
		t.Errorf("Expected change for settings.json, got %s", changes[0].Path)
	}
}

// TestDetectChangesDoesNotDeleteNewlyExcludedFile guards a real bug (PR #86
// review): a file already tracked in state, now covered by a newly-added
// exclude pattern, is absent from GetLocalFiles' result because it was
// filtered out there - not because it was deleted from disk. Without this
// check, that absence was indistinguishable from an actual deletion, so
// the next push issued a DeleteBatch for it, destroying the remote copy
// that push-only exclusion is documented to leave available for pulls
// elsewhere. The file still exists on disk throughout this test.
func TestDetectChangesDoesNotDeleteNewlyExcludedFile(t *testing.T) {
	tmpDir := t.TempDir()
	state := NewState()

	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), []byte("{}"), 0644); err != nil {
		t.Fatalf("Failed to create file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "secret.json"), []byte("{}"), 0644); err != nil {
		t.Fatalf("Failed to create file: %v", err)
	}

	// Track both files as already pushed, as if they were synced before
	// "secret.json" was added to an exclude list.
	state.Files["settings.json"] = &FileState{Hash: "x"}
	state.Files["secret.json"] = &FileState{Hash: "y"}
	hashSettings, err := HashFile(filepath.Join(tmpDir, "settings.json"))
	if err != nil {
		t.Fatalf("HashFile: %v", err)
	}
	state.Files["settings.json"].Hash = hashSettings

	excludeFn := func(relPath string) bool { return relPath == "secret.json" }
	changes, err := state.DetectChanges(tmpDir, []string{"settings.json", "secret.json"}, excludeFn)
	if err != nil {
		t.Fatalf("DetectChanges with exclude failed: %v", err)
	}

	for _, c := range changes {
		if c.Path == "secret.json" {
			t.Fatalf("secret.json must not be reported as a change (got action %q) - it still exists on disk, it's just excluded", c.Action)
		}
	}
	if _, stillTracked := state.Files["secret.json"]; !stillTracked {
		t.Fatalf("secret.json's state entry should be untouched by exclusion, not removed")
	}
}

func TestIsEmpty(t *testing.T) {
	state := NewState()

	if !state.IsEmpty() {
		t.Error("new state should be empty")
	}

	// Add a file — no longer empty
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(tmpFile, []byte("test"), 0644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(tmpFile)
	state.UpdateFile("test.txt", info, "hash")

	if state.IsEmpty() {
		t.Error("state with files should not be empty")
	}

	// Remove file but set LastSync — still not empty
	state.RemoveFile("test.txt")
	state.LastSync = time.Now()

	if state.IsEmpty() {
		t.Error("state with LastSync set should not be empty")
	}
}

func TestGetMCPBaseline_Empty(t *testing.T) {
	state := NewState()

	servers, err := state.GetMCPBaseline()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if servers != nil {
		t.Error("expected nil servers for empty baseline")
	}
}

func TestSetAndGetMCPBaseline(t *testing.T) {
	state := NewState()

	servers := MCPServers{
		"test-server": json.RawMessage(`{"command":"node","args":["server.js"]}`),
	}

	if err := state.SetMCPBaseline(servers); err != nil {
		t.Fatalf("SetMCPBaseline failed: %v", err)
	}

	got, err := state.GetMCPBaseline()
	if err != nil {
		t.Fatalf("GetMCPBaseline failed: %v", err)
	}

	if len(got) != 1 {
		t.Fatalf("expected 1 server, got %d", len(got))
	}
	if _, ok := got["test-server"]; !ok {
		t.Error("expected test-server in baseline")
	}
}

func TestSetMCPBaseline_Nil(t *testing.T) {
	state := NewState()

	// Set something first
	servers := MCPServers{
		"s": json.RawMessage(`{"command":"node"}`),
	}
	if err := state.SetMCPBaseline(servers); err != nil {
		t.Fatal(err)
	}

	// Set nil clears it
	if err := state.SetMCPBaseline(nil); err != nil {
		t.Fatalf("SetMCPBaseline(nil) failed: %v", err)
	}

	got, err := state.GetMCPBaseline()
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Error("expected nil after setting nil baseline")
	}
}

func TestStateSaveAndLoad(t *testing.T) {
	tmpDir := t.TempDir()

	state := NewState()
	state.savePath = filepath.Join(tmpDir, "state.json")

	// Add a file
	tmpFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(tmpFile, []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(tmpFile)
	state.UpdateFile("test.txt", info, "somehash")
	state.LastSync = time.Now().Truncate(time.Second)

	if err := state.Save(); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Load it back
	loaded, err := LoadStateFromDir(tmpDir)
	if err != nil {
		t.Fatalf("LoadStateFromDir failed: %v", err)
	}

	if len(loaded.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(loaded.Files))
	}

	f := loaded.GetFile("test.txt")
	if f == nil {
		t.Fatal("expected test.txt in loaded state")
	}
	if f.Hash != "somehash" {
		t.Errorf("expected hash 'somehash', got %q", f.Hash)
	}
}

// TestLoadCorruptStateRecovers reproduces issue #50: a corrupt state.json
// (e.g. trailing '}' from a half-written or concurrent write) must not brick
// push/pull. Loading should self-heal by backing up the corrupt file and
// returning a fresh state, since state.json is a regenerable cache.
func TestLoadCorruptStateRecovers(t *testing.T) {
	tmpDir := t.TempDir()
	statePath := filepath.Join(tmpDir, "state.json")

	// Valid JSON followed by a stray '}' -> "invalid character '}' after top-level value"
	if err := os.WriteFile(statePath, []byte(`{"files":{},"device_id":"x"}}`), 0600); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadStateFromDir(tmpDir)
	if err != nil {
		t.Fatalf("expected recovery from corrupt state, got error: %v", err)
	}
	if loaded == nil || loaded.Files == nil {
		t.Fatal("expected a usable fresh state after recovery")
	}

	// The corrupt file should have been moved aside, not deleted, so the user
	// can recover it if needed.
	matches, _ := filepath.Glob(statePath + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("expected exactly one backup of the corrupt state, found %d", len(matches))
	}

	// A subsequent Save must produce parseable state.
	if err := loaded.Save(); err != nil {
		t.Fatalf("Save after recovery failed: %v", err)
	}
	if _, err := LoadStateFromDir(tmpDir); err != nil {
		t.Fatalf("reload after recovery failed: %v", err)
	}
}

func TestGetLocalFilesSkipsSymlinksInDirectories(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a subdirectory
	subDir := filepath.Join(tmpDir, "subdir")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("Failed to create subdir: %v", err)
	}

	// Create a regular file in the subdirectory
	regularFile := filepath.Join(subDir, "regular.txt")
	if err := os.WriteFile(regularFile, []byte("content"), 0644); err != nil {
		t.Fatalf("Failed to create regular file: %v", err)
	}

	// Create a symlink in the subdirectory
	symlink := filepath.Join(subDir, "symlink.txt")
	if err := os.Symlink(regularFile, symlink); err != nil {
		// Skip test if symlinks aren't supported
		t.Skip("Symlinks not supported on this system")
	}

	localFiles, err := GetLocalFiles(tmpDir, []string{"subdir"})
	if err != nil {
		t.Fatalf("GetLocalFiles failed: %v", err)
	}

	// Regular file should be included
	if _, ok := localFiles["subdir/regular.txt"]; !ok {
		t.Error("Regular file in subdir should be included")
	}

	// Symlink inside directory walk should be skipped
	if _, ok := localFiles["subdir/symlink.txt"]; ok {
		t.Error("Symlink in subdir should be skipped during directory walk")
	}
}
