// Package paths provides business logic for managing sync paths and exclude filters.
// It separates the path management concerns from CLI and config layers.
package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tawanorg/claude-sync/internal/config"
)

// DefaultSyncPaths returns the built-in paths synced by default for the given
// scope. It delegates to config so the paths shown by the CLI can never drift
// from the paths the syncer actually walks — the two lists were maintained
// separately before, which left workflows/ advertised but never synced and made
// `paths list` report full-scope defaults to sessions-scoped users.
func DefaultSyncPaths(scope string) []string {
	return config.ScopedSyncPaths(scope)
}

// ValidatePath rejects sync path entries that would escape ~/.claude.
//
// Sync paths were a hardcoded constant until the sync_paths override was wired
// up, so nothing validated them. They are now user-supplied input that becomes
// a filesystem walk root on push and a write target on pull, where a traversing
// entry would read and write outside the sync root.
func ValidatePath(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("path cannot be empty")
	}
	if filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
		return fmt.Errorf("path must be relative to ~/.claude, got absolute path %q", path)
	}
	if vol := filepath.VolumeName(path); vol != "" {
		return fmt.Errorf("path must be relative to ~/.claude, got %q", path)
	}

	// Clean resolves ".." segments; anything still climbing escapes the root.
	cleaned := filepath.ToSlash(filepath.Clean(path))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("path %q escapes ~/.claude", path)
	}
	return nil
}

// Manager handles sync path and exclude filter operations.
// It provides the business logic separate from config persistence.
type Manager struct {
	syncPaths    []string
	excludes     []string
	pushExcludes []string // additional excludes applied to push only
	pullExcludes []string // additional excludes applied to pull only
	claudeDir    string
	scope        string
	defaultSet   map[string]struct{}
}

// NewManager creates a Manager with the given paths and excludes. pushExcludes
// and pullExcludes are the directional excludes (config's push_exclude and
// pull_exclude) layered on top of excludes in each direction — see
// Config.IsPushExcluded / IsPullExcluded. If claudeDir is empty, it defaults
// to ~/.claude. The scope determines which path set counts as "default", so
// a sessions-scoped config is not shown or reset against the full-scope list.
func NewManager(syncPaths, excludes, pushExcludes, pullExcludes []string, claudeDir, scope string) *Manager {
	if claudeDir == "" {
		home, _ := os.UserHomeDir()
		claudeDir = filepath.Join(home, ".claude")
	}

	defaults := DefaultSyncPaths(scope)

	// Build default set for quick lookup
	defaultSet := make(map[string]struct{}, len(defaults))
	for _, p := range defaults {
		defaultSet[p] = struct{}{}
	}

	// Use defaults if no custom paths
	if len(syncPaths) == 0 {
		syncPaths = append([]string{}, defaults...)
	}

	return &Manager{
		syncPaths:    syncPaths,
		excludes:     excludes,
		pushExcludes: pushExcludes,
		pullExcludes: pullExcludes,
		claudeDir:    claudeDir,
		scope:        scope,
		defaultSet:   defaultSet,
	}
}

// SyncPaths returns the current sync paths.
func (m *Manager) SyncPaths() []string {
	return m.syncPaths
}

// Excludes returns the current exclude patterns (applied to both push and
// pull).
func (m *Manager) Excludes() []string {
	return m.excludes
}

// PushExcludes returns the current push-only exclude patterns.
func (m *Manager) PushExcludes() []string {
	return m.pushExcludes
}

// PullExcludes returns the current pull-only exclude patterns.
func (m *Manager) PullExcludes() []string {
	return m.pullExcludes
}

// AddResult contains the result of an Add operation.
type AddResult struct {
	Added           bool
	AlreadyExists   bool
	PathMissing     bool
	ExcludesRemoved int
	// Invalid is set when the path escapes ~/.claude; nothing was changed.
	Invalid error
	// OutOfScope is set when the path is not reachable under the current
	// sessions scope, so it would be filtered out before reaching the syncer.
	OutOfScope bool
}

// Add adds a path to the sync list.
// If the path was previously excluded, conflicting excludes are removed.
// Returns details about what changed.
func (m *Manager) Add(path string) AddResult {
	result := AddResult{}

	if err := ValidatePath(path); err != nil {
		result.Invalid = err
		return result
	}

	// A sessions-scoped config intersects sync_paths with SessionSyncPaths, so
	// an out-of-scope entry would be silently dropped at sync time. Report it
	// here rather than writing config the syncer will ignore.
	if m.scope == config.ScopeSessions {
		if _, inScope := m.defaultSet[path]; !inScope {
			result.OutOfScope = true
			return result
		}
	}

	// Check if already in list
	for _, p := range m.syncPaths {
		if p == path {
			result.AlreadyExists = true
			return result
		}
	}

	// Check if path exists
	fullPath := filepath.Join(m.claudeDir, path)
	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		result.PathMissing = true
	}

	// Add to sync paths
	m.syncPaths = append(m.syncPaths, path)
	result.Added = true

	// Remove conflicting excludes
	newExcludes := m.excludes[:0:0]
	for _, e := range m.excludes {
		base := strings.TrimSuffix(strings.TrimSuffix(e, "/**"), "/*")
		if base == path || e == path {
			result.ExcludesRemoved++
			continue
		}
		newExcludes = append(newExcludes, e)
	}
	m.excludes = newExcludes

	return result
}

// RemoveResult contains the result of a Remove operation.
type RemoveResult struct {
	Removed      bool
	NotFound     bool
	ExcludeAdded string
	IsDefault    bool
}

// Remove removes a path from the sync list.
// Default paths are also added to excludes so they stay off after reset.
// Custom paths are simply removed.
func (m *Manager) Remove(path string) RemoveResult {
	result := RemoveResult{}

	// Find the path
	found := -1
	for i, p := range m.syncPaths {
		if p == path {
			found = i
			break
		}
	}

	if found == -1 {
		result.NotFound = true
		return result
	}

	// Remove from sync paths
	m.syncPaths = append(m.syncPaths[:found], m.syncPaths[found+1:]...)
	result.Removed = true

	// Check if it's a default path
	_, isDefault := m.defaultSet[path]
	result.IsDefault = isDefault

	// For default paths, add exclude so it survives reset
	if isDefault {
		excludePattern := path
		// Check if it's a directory
		fullPath := filepath.Join(m.claudeDir, path)
		if fi, err := os.Stat(fullPath); err == nil && fi.IsDir() {
			excludePattern = path + "/*"
		}

		// Check if already excluded
		alreadyExcluded := false
		for _, e := range m.excludes {
			if e == excludePattern {
				alreadyExcluded = true
				break
			}
		}
		if !alreadyExcluded {
			m.excludes = append(m.excludes, excludePattern)
			result.ExcludeAdded = excludePattern
		}
	}

	return result
}

// AddExcludeResult contains the result of an AddExclude operation.
type AddExcludeResult struct {
	Added         bool
	AlreadyExists bool
	IsSyncPath    bool
}

// AddExclude adds a glob pattern to the exclude list (applied to both push
// and pull). Returns an error indicator if the pattern matches a top-level
// sync path (user should use Remove instead).
func (m *Manager) AddExclude(pattern string) AddExcludeResult {
	return m.addExcludeTo(&m.excludes, pattern)
}

// AddPushExclude adds a glob pattern to the push-only exclude list: this
// machine will no longer push matching paths, but can still pull them.
// Returns an error indicator if the pattern matches a top-level sync path.
func (m *Manager) AddPushExclude(pattern string) AddExcludeResult {
	return m.addExcludeTo(&m.pushExcludes, pattern)
}

// AddPullExclude adds a glob pattern to the pull-only exclude list: this
// machine will no longer pull matching paths, but can still push them.
// Returns an error indicator if the pattern matches a top-level sync path.
func (m *Manager) AddPullExclude(pattern string) AddExcludeResult {
	return m.addExcludeTo(&m.pullExcludes, pattern)
}

// addExcludeTo implements AddExclude/AddPushExclude/AddPullExclude against
// whichever list the caller points it at. A pattern already present in a
// *different* list (e.g. already in the general excludes while adding to
// push-only) is still added — the lists are independent, and effective
// exclusion in a given direction is their union (see Config.IsPushExcluded
// / IsPullExcluded), so duplication across lists is harmless, only
// duplication *within* one list is rejected.
func (m *Manager) addExcludeTo(list *[]string, pattern string) AddExcludeResult {
	result := AddExcludeResult{}

	// Check if it matches a sync path (should use Remove instead)
	for _, p := range m.syncPaths {
		if p == pattern {
			result.IsSyncPath = true
			return result
		}
	}

	// Check if already in this list
	for _, e := range *list {
		if e == pattern {
			result.AlreadyExists = true
			return result
		}
	}

	*list = append(*list, pattern)
	result.Added = true
	return result
}

// RemoveExcludeResult contains the result of a RemoveExclude operation.
type RemoveExcludeResult struct {
	Removed  bool
	NotFound bool
}

// RemoveExclude removes a pattern from the exclude list (both directions).
func (m *Manager) RemoveExclude(pattern string) RemoveExcludeResult {
	return removeExcludeFrom(&m.excludes, pattern)
}

// RemovePushExclude removes a pattern from the push-only exclude list.
func (m *Manager) RemovePushExclude(pattern string) RemoveExcludeResult {
	return removeExcludeFrom(&m.pushExcludes, pattern)
}

// RemovePullExclude removes a pattern from the pull-only exclude list.
func (m *Manager) RemovePullExclude(pattern string) RemoveExcludeResult {
	return removeExcludeFrom(&m.pullExcludes, pattern)
}

// removeExcludeFrom implements RemoveExclude/RemovePushExclude/RemovePullExclude
// against whichever list the caller points it at.
func removeExcludeFrom(list *[]string, pattern string) RemoveExcludeResult {
	result := RemoveExcludeResult{}

	found := -1
	for i, e := range *list {
		if e == pattern {
			found = i
			break
		}
	}

	if found == -1 {
		result.NotFound = true
		return result
	}

	*list = append((*list)[:found], (*list)[found+1:]...)
	result.Removed = true
	return result
}

// Reset restores default sync paths and clears all excludes, including the
// directional push/pull ones.
func (m *Manager) Reset() {
	m.syncPaths = append([]string{}, DefaultSyncPaths(m.scope)...)
	m.excludes = nil
	m.pushExcludes = nil
	m.pullExcludes = nil
}

// IsDefault returns true if the path is a built-in default.
func (m *Manager) IsDefault(path string) bool {
	_, ok := m.defaultSet[path]
	return ok
}

// HasPath returns true if the path is in the current sync list.
func (m *Manager) HasPath(path string) bool {
	for _, p := range m.syncPaths {
		if p == path {
			return true
		}
	}
	return false
}

// HasExclude returns true if the pattern is in the exclude list.
func (m *Manager) HasExclude(pattern string) bool {
	return containsPattern(m.excludes, pattern)
}

// HasPushExclude returns true if the pattern is in the push-only exclude list.
func (m *Manager) HasPushExclude(pattern string) bool {
	return containsPattern(m.pushExcludes, pattern)
}

// HasPullExclude returns true if the pattern is in the pull-only exclude list.
func (m *Manager) HasPullExclude(pattern string) bool {
	return containsPattern(m.pullExcludes, pattern)
}

func containsPattern(list []string, pattern string) bool {
	for _, e := range list {
		if e == pattern {
			return true
		}
	}
	return false
}

// Status returns information about the current sync configuration.
type Status struct {
	SyncPaths       []string
	Excludes        []string
	PushExcludes    []string // push-only excludes, on top of Excludes
	PullExcludes    []string // pull-only excludes, on top of Excludes
	CustomPaths     []string // Non-default paths
	RemovedDefaults []string // Defaults that were removed (in excludes)
	IsCustomized    bool
}

// Status returns the current sync configuration status.
func (m *Manager) Status() Status {
	s := Status{
		SyncPaths:    m.syncPaths,
		Excludes:     m.excludes,
		PushExcludes: m.pushExcludes,
		PullExcludes: m.pullExcludes,
	}

	// Find custom paths (not in defaults)
	for _, p := range m.syncPaths {
		if _, isDefault := m.defaultSet[p]; !isDefault {
			s.CustomPaths = append(s.CustomPaths, p)
		}
	}

	// Find removed defaults (in excludes)
	for _, e := range m.excludes {
		base := strings.TrimSuffix(strings.TrimSuffix(e, "/**"), "/*")
		if _, isDefault := m.defaultSet[base]; isDefault {
			s.RemovedDefaults = append(s.RemovedDefaults, base)
		}
	}

	s.IsCustomized = len(s.CustomPaths) > 0 || len(s.RemovedDefaults) > 0 ||
		len(m.excludes) > 0 || len(m.pushExcludes) > 0 || len(m.pullExcludes) > 0
	return s
}
