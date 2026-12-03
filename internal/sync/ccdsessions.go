package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/tawanorg/claude-sync/internal/storage"
)

// Claude Code Desktop session-record sync.
//
// The desktop app renders its sidebar from per-machine session records:
// %APPDATA%\Claude\claude-code-sessions\<install-id>\<org-id>\local_*.json.
// Each record carries the title, cwd (project grouping), archive state, and a
// cliSessionId pointing at the transcript in ~/.claude/projects — which this
// tool already syncs. Syncing the records gives every machine's sidebar the
// same conversation list, backed by the transcripts the regular sync delivers.
//
// Remote layout: _ccd-sessions/<org-id>/local_<uuid>.json (encrypted+gzip like
// everything else). The install-id segment is machine-specific and is
// deliberately NOT part of the remote key: on pull, records land under the
// pulling machine's own install directory. Records merge last-writer-wins by
// the record's own lastActivityAt field; remote records are never deleted when
// local ones disappear (same only-grows policy as history.jsonl).
//
// Trust state is intentionally out of scope: it lives in ~/.claude.json and
// gates execution of project hooks/CLAUDE.md — syncing it would let a
// compromised bucket pre-trust projects on every machine.

// CCDSessionsPrefix is the reserved remote prefix for desktop session records.
const CCDSessionsPrefix = "_ccd-sessions/"

// ccdPointerFreshWindow guards against racing the desktop app's own write: a
// pointer file modified more recently than this is left alone on pull, since
// that most likely means Desktop has the session open right now on this
// machine.
const ccdPointerFreshWindow = 5 * time.Minute

// SetCCDSessionsDir overrides the desktop-app session store location
// (default: auto-detected next to the claude dir; tests inject a temp dir).
func (s *Syncer) SetCCDSessionsDir(dir string) { s.ccdDir = dir }

// ccdSessionsDir returns the desktop-app session store, or "" when this
// machine has none (feature silently disabled).
//
// Layouts differ per OS, and Windows alone has three: the current packaged
// layout at <profile>/AppData/Local/Claude-Data/claude_<id>/claude-code-sessions
// (found by testing against a real Windows install — <id> matches the MSIX
// package's own suffix, e.g. Claude_pzs8sxrjxfjjc -> claude_pzs8sxrjxfjjc);
// the legacy direct-install path at
// <profile>/AppData/Roaming/Claude/claude-code-sessions, which an upgraded
// install can leave behind populated with old records even though Desktop no
// longer writes there — a stale store that must not shadow the real one; and
// the MSIX redirect fallback, where Roaming is a redirect into the package's
// private store that WSL's drvfs cannot traverse (os.Stat fails), physically
// at <profile>/AppData/Local/Packages/Claude_*/LocalCache/Roaming/Claude/....
// macOS uses <profile>/Library/Application Support/Claude/claude-code-sessions.
// Linux uses $XDG_CONFIG_HOME/Claude/claude-code-sessions, falling back to
// <profile>/.config/Claude/claude-code-sessions when XDG_CONFIG_HOME is unset
// — matching Electron's own app-data resolution on each OS. The original
// version of this function only probed the Windows paths, so Desktop session
// sync silently did nothing on Linux and macOS regardless of the app being
// installed there; found by testing against a Linux Desktop install.
func (s *Syncer) ccdSessionsDir() string {
	if s.ccdDir != "" {
		return s.ccdDir
	}
	profile := filepath.Dir(s.claudeDir)

	switch runtime.GOOS {
	case "windows":
		return ccdWindowsSessionsDir(profile)
	case "darwin":
		dir := filepath.Join(profile, "Library", "Application Support", "Claude", "claude-code-sessions")
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		return ""
	default: // linux and other unix-likes
		configHome := os.Getenv("XDG_CONFIG_HOME")
		if configHome == "" {
			configHome = filepath.Join(profile, ".config")
		}
		dir := filepath.Join(configHome, "Claude", "claude-code-sessions")
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		return ""
	}
}

// ccdWindowsSessionsDir picks among Windows' three possible store layouts.
// Candidates are tried in order from most to least current: a stale leftover
// from an older install must never shadow the real one. Within the two
// globbed candidates (current packaged layout, MSIX redirect fallback),
// a hostile or stale package dir matching the glob must also not shadow the
// real one, so the one actually holding records wins; a single empty match
// is still accepted (fresh install, records arrive via pull).
func ccdWindowsSessionsDir(profile string) string {
	preferHoldingRecords := func(pattern string) (dir string, ok bool) {
		matches, _ := filepath.Glob(pattern)
		first := ""
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil || !info.IsDir() {
				continue
			}
			if first == "" {
				first = m
			}
			if recs, err := ccdLocalRecords(m); err == nil && len(recs) > 0 {
				return m, true
			}
		}
		return first, first != ""
	}

	if dir, ok := preferHoldingRecords(filepath.Join(profile, "AppData", "Local", "Claude-Data", "claude_*", "claude-code-sessions")); ok {
		return dir
	}

	if dir := filepath.Join(profile, "AppData", "Roaming", "Claude", "claude-code-sessions"); func() bool {
		info, err := os.Stat(dir)
		return err == nil && info.IsDir()
	}() {
		return dir
	}

	if dir, ok := preferHoldingRecords(filepath.Join(profile, "AppData", "Local", "Packages",
		"Claude_*", "LocalCache", "Roaming", "Claude", "claude-code-sessions")); ok {
		return dir
	}

	return ""
}

// ccdSafeSegment allows only the flat charset used by real org ids
// (UUIDs) and record filenames (local_<uuid>.json): no separators, no dots
// except the .json suffix's, no way to spell "..".
func ccdSafeSegment(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 128 {
		return false
	}
	dots := 0
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		case r == '.':
			dots++
		default:
			return false
		}
	}
	return dots <= 1
}

// ccdRecordMeta is the subset of a session record needed for merging.
type ccdRecordMeta struct {
	LastActivityAt int64  `json:"lastActivityAt"`
	CLISessionID   string `json:"cliSessionId"`
}

func ccdLastActivity(data []byte) int64 {
	var m ccdRecordMeta
	if json.Unmarshal(data, &m) != nil {
		return 0
	}
	return m.LastActivityAt
}

// ccdCLISessionID extracts a record's cliSessionId, the join key back to the
// transcript in ~/.claude/projects this tool already syncs.
func ccdCLISessionID(data []byte) string {
	var m ccdRecordMeta
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	return m.CLISessionID
}

// ccdSyncedSessionIDs returns the transcript basenames (without .jsonl) under
// ~/.claude/projects that this device actually syncs. A pointer whose
// cliSessionId isn't in this set names a transcript this device doesn't have
// or has excluded — syncing it would leave a dangling sidebar entry elsewhere
// that 404s when clicked.
func (s *Syncer) ccdSyncedSessionIDs() map[string]bool {
	ids := make(map[string]bool)
	projectsDir := filepath.Join(s.claudeDir, "projects")
	projectDirs, err := os.ReadDir(projectsDir)
	if err != nil {
		return ids
	}
	for _, projectDir := range projectDirs {
		if !projectDir.IsDir() {
			continue
		}
		relDir := filepath.ToSlash(filepath.Join("projects", projectDir.Name()))
		if s.isExcluded(relDir) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(projectsDir, projectDir.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			if s.isExcluded(relDir + "/" + name) {
				continue
			}
			ids[strings.TrimSuffix(name, ".jsonl")] = true
		}
	}
	return ids
}

// ccdNewerThan reports whether record a should win over record b: higher
// lastActivityAt wins; on a tie with different bytes, the higher hash wins on
// every machine, so ties converge instead of ping-ponging forever.
func ccdNewerThan(a, b []byte) bool {
	la, lb := ccdLastActivity(a), ccdLastActivity(b)
	if la != lb {
		return la > lb
	}
	return HashBytes(a) > HashBytes(b)
}

// ccdStripLocalFields removes permission-adjacent fields from a record before
// it crosses machines: permissionMode and enabledMcpTools are this machine's
// permission decisions, and syncing them would let a crafted record pre-open
// tool access on every machine — the same reasoning that keeps trust state
// local. The rewrite is deterministic (sorted keys) so both sides normalize
// to identical bytes.
func ccdStripLocalFields(data []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return data
	}
	delete(m, "permissionMode")
	delete(m, "enabledMcpTools")
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}

// ccdWriteAtomic writes via temp+rename: the desktop app is always running
// during hook-driven syncs and reads these files — it must never observe a
// half-written record.
func ccdWriteAtomic(dest string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".ccd-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return ccdRenameWithRetry(tmp.Name(), dest)
}

// ccdRenameWithRetry retries os.Rename a few times on failure. On Windows,
// MoveFileEx(MOVEFILE_REPLACE_EXISTING) — what os.Rename uses there — fails
// with a sharing violation if the destination is open without
// FILE_SHARE_DELETE at that instant, which happens routinely here: Desktop
// itself holds this exact record open (reading it for the sidebar, or a file
// watcher) while we try to replace it. The failure is transient — Desktop
// doesn't hold the handle continuously — so a short bounded retry clears it
// almost every time instead of dropping the pulled record on the floor.
func ccdRenameWithRetry(oldpath, newpath string) error {
	const attempts = 5
	delay := 10 * time.Millisecond
	var err error
	for i := 0; i < attempts; i++ {
		if err = os.Rename(oldpath, newpath); err == nil {
			return nil
		}
		if i == attempts-1 {
			break
		}
		time.Sleep(delay)
		delay *= 2
	}
	return err
}

// ccdLocalRecords maps remote key -> local file path for every session
// record in every install directory of the store.
func ccdLocalRecords(ccdDir string) (map[string]string, error) {
	records := make(map[string]string)
	installs, err := os.ReadDir(ccdDir)
	if err != nil {
		return nil, err
	}
	for _, inst := range installs {
		if !inst.IsDir() {
			continue
		}
		orgs, err := os.ReadDir(filepath.Join(ccdDir, inst.Name()))
		if err != nil {
			continue
		}
		for _, org := range orgs {
			if !org.IsDir() {
				continue
			}
			files, err := os.ReadDir(filepath.Join(ccdDir, inst.Name(), org.Name()))
			if err != nil {
				continue
			}
			for _, f := range files {
				if f.IsDir() || !strings.HasPrefix(f.Name(), "local_") || !strings.HasSuffix(f.Name(), ".json") {
					continue
				}
				key := CCDSessionsPrefix + org.Name() + "/" + f.Name()
				path := filepath.Join(ccdDir, inst.Name(), org.Name(), f.Name())
				// Multiple install dirs (reinstalls) can hold the same record;
				// keep the one that wins LWW, not the alphabetically last dir.
				if prev, ok := records[key]; ok {
					prevData, _ := os.ReadFile(prev)
					curData, _ := os.ReadFile(path)
					if !ccdNewerThan(curData, prevData) {
						continue
					}
				}
				records[key] = path
			}
		}
	}
	return records, nil
}

// ccdInstallDir picks the install directory pulled records are written into:
// the most recently modified one (the active install). Empty when none exist.
func ccdInstallDir(ccdDir string) string {
	installs, err := os.ReadDir(ccdDir)
	if err != nil {
		return ""
	}
	type cand struct {
		name string
		mod  int64
	}
	var cands []cand
	for _, inst := range installs {
		if !inst.IsDir() {
			continue
		}
		info, err := inst.Info()
		if err != nil {
			continue
		}
		cands = append(cands, cand{inst.Name(), info.ModTime().UnixNano()})
	}
	if len(cands) == 0 {
		return ""
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod > cands[j].mod })
	return filepath.Join(ccdDir, cands[0].name)
}

// pushCCDSessions uploads changed session records, letting a newer remote
// copy win. Errors are collected per record; one bad record never blocks the
// rest.
func (s *Syncer) pushCCDSessions(ctx context.Context, result *SyncResult) {
	ccdDir := s.ccdSessionsDir()
	if ccdDir == "" {
		return
	}
	records, err := ccdLocalRecords(ccdDir)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("ccd sessions: %w", err))
		return
	}
	syncedIDs := s.ccdSyncedSessionIDs()

	for key, path := range records {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// A torn read (the app writes concurrently) must never become the
		// bucket copy; skip and let the next sync retry a settled file.
		if !json.Valid(raw) {
			continue
		}
		// A pointer whose transcript this device doesn't sync would become a
		// dangling sidebar entry elsewhere — nothing to open.
		if !syncedIDs[ccdCLISessionID(raw)] {
			continue
		}
		local := ccdStripLocalFields(raw)
		// cwd/originCwd are absolute paths on this machine (e.g.
		// /home/user/claude/blink-re or C:\Users\alice\claude\blink-re).
		// Desktop uses the record's own cwd, not just the transcript's, to
		// group and open a session, so it needs the same ${HOME} token
		// translation the transcript content already gets — otherwise a
		// record pulled onto a different OS/user carries a path that
		// doesn't exist there and Desktop can't resolve the session. key
		// always ends in .json, so NormalizeContent always treats this as a
		// single JSON object (never freeform text).
		local = s.paths.NormalizeContent(key, local)
		hash := HashBytes(local)
		if st := s.state.GetFile(key); st != nil && st.Hash == hash {
			continue
		}

		// Changed or new: only upload over a losing remote copy.
		if _, err := s.storage.Head(ctx, key); err == nil {
			remote, err := s.fetchDecoded(ctx, key, key)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("%s: %w", key, err))
				continue
			}
			if !ccdNewerThan(local, remote) && HashBytes(remote) != hash {
				// Remote wins; pull will adopt it. Leave state stale.
				continue
			}
		} else if !storage.IsNotFound(err) {
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", key, err))
			continue
		}

		if err := s.uploadEncoded(ctx, key, local); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", key, err))
			continue
		}
		info, err := os.Stat(path)
		if err == nil {
			s.state.UpdateFile(key, info, hash)
			s.state.MarkUploaded(key)
		}
		result.Uploaded = append(result.Uploaded, key)
	}
}

// pullCCDSessions materializes newer remote records into this machine's own
// install directory.
func (s *Syncer) pullCCDSessions(ctx context.Context, result *SyncResult) {
	ccdDir := s.ccdSessionsDir()
	if ccdDir == "" {
		return
	}
	installDir := ccdInstallDir(ccdDir)
	if installDir == "" {
		return
	}

	objects, err := s.storage.List(ctx, CCDSessionsPrefix)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("ccd sessions: %w", err))
		return
	}
	syncedIDs := s.ccdSyncedSessionIDs()

	for _, obj := range objects {
		rel := strings.TrimPrefix(obj.Key, CCDSessionsPrefix)
		parts := strings.Split(rel, "/")
		if len(parts) != 2 || !strings.HasPrefix(parts[1], "local_") || !strings.HasSuffix(parts[1], ".json") {
			continue
		}
		org, name := parts[0], parts[1]
		// The bucket is treated as hostile: both segments become filepath.Join
		// components, so restrict them to the flat charset real org ids and
		// record names use — this forbids "..", backslashes, and anything
		// path-like.
		if !ccdSafeSegment(org) || !ccdSafeSegment(name) {
			continue
		}

		if st := s.state.GetFile(obj.Key); st != nil && !obj.LastModified.After(st.Uploaded) {
			continue
		}

		remote, err := s.fetchDecoded(ctx, obj.Key, obj.Key)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", obj.Key, err))
			continue
		}
		// Never materialize invalid JSON into the app's live store, and strip
		// permission-adjacent fields a hostile or older-binary record carries.
		if !json.Valid(remote) {
			continue
		}
		remote = ccdStripLocalFields(remote)
		// Resolve ${HOME} tokens back to this machine's own paths — the
		// mirror of the NormalizeContent call in pushCCDSessions. Without
		// this, a record pulled from another OS/user keeps that machine's
		// literal cwd, and Desktop can't find the project or the transcript
		// under it. obj.Key always ends in .json: a session record is
		// always a single JSON object.
		remote = s.paths.ResolveContent(obj.Key, remote)
		// A pointer whose transcript this device doesn't sync would be a
		// dangling sidebar entry — nothing to open.
		if !syncedIDs[ccdCLISessionID(remote)] {
			continue
		}

		dest := filepath.Join(installDir, org, name)
		if raw, err := os.ReadFile(dest); err == nil {
			local := ccdStripLocalFields(raw)
			if HashBytes(local) == HashBytes(remote) {
				continue
			}
			if info, statErr := os.Stat(dest); statErr == nil && time.Since(info.ModTime()) < ccdPointerFreshWindow {
				// Desktop is likely writing this file right now on this
				// machine; don't race it. The next pull will retry once it
				// settles.
				continue
			}
			if !ccdNewerThan(remote, local) {
				// Local wins; push publishes when needed.
				continue
			}
		}

		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", obj.Key, err))
			continue
		}
		if err := ccdWriteAtomic(dest, remote); err != nil {
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", obj.Key, err))
			continue
		}
		info, err := os.Stat(dest)
		if err == nil {
			// state.Hash must be comparable with the hash pushCCDSessions computes
			// next time it reads this same file back off disk — the tokenized
			// (NormalizeContent) form, not the locally-resolved bytes just written
			// to dest. Hashing the resolved form here made every subsequent push
			// see a "changed" record and re-upload it, every cycle, even when
			// nothing had actually changed.
			s.state.UpdateFile(obj.Key, info, HashBytes(s.paths.NormalizeContent(obj.Key, remote)))
			s.state.MarkUploaded(obj.Key)
		}
		result.Downloaded = append(result.Downloaded, obj.Key)
	}
}
