package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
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

// CCDTombstonesPrefix is the reserved remote prefix for forgotten-session
// markers. Session records only ever grow through ordinary push/pull (see
// above), so ForgetCCDSession's permanent removal needs its own propagation:
// a tombstone here, keyed by the forgotten sessionId/cliSessionId, tells
// every other machine's push to delete its own stale local copy instead of
// re-uploading it, and every pull to delete a resurrected remote copy
// instead of re-materializing it.
const CCDTombstonesPrefix = "_ccd-tombstones/"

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

// ccdWindowsSessionsDir picks among Windows' three possible store layouts:
// the current packaged layout, the legacy Roaming layout, and the MSIX
// redirect fallback — in that priority order. Every candidate directory
// across all three layouts is searched, in priority order, for one that
// actually holds records before any empty candidate is accepted: otherwise
// a stale leftover from an older install (empty, or present but empty) would
// shadow a real, populated store that happens to sit in a lower-priority
// layout. Only when nothing holds records does layout priority decide the
// fallback — picking the first candidate that exists at all, so a fresh
// install with no records yet (they arrive via pull) still gets a usable
// directory.
func ccdWindowsSessionsDir(profile string) string {
	var candidates []string
	if matches, _ := filepath.Glob(filepath.Join(profile, "AppData", "Local", "Claude-Data", "claude_*", "claude-code-sessions")); len(matches) > 0 {
		candidates = append(candidates, matches...)
	}
	candidates = append(candidates, filepath.Join(profile, "AppData", "Roaming", "Claude", "claude-code-sessions"))
	if matches, _ := filepath.Glob(filepath.Join(profile, "AppData", "Local", "Packages",
		"Claude_*", "LocalCache", "Roaming", "Claude", "claude-code-sessions")); len(matches) > 0 {
		candidates = append(candidates, matches...)
	}

	firstExisting := ""
	for _, c := range candidates {
		info, err := os.Stat(c)
		if err != nil || !info.IsDir() {
			continue
		}
		if firstExisting == "" {
			firstExisting = c
		}
		if recs, err := ccdLocalRecords(c); err == nil && len(recs) > 0 {
			return c
		}
	}
	return firstExisting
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

// ccdSyncedSessionIDs returns the cliSessionIds of every transcript this
// device actually syncs in the given direction. A pointer whose
// cliSessionId isn't in this set names a transcript this device doesn't have
// or has excluded — syncing it would leave a dangling sidebar entry elsewhere
// that 404s when clicked.
//
// It scans via the same effective local-file set regular push/pull uses
// (syncPaths + an isExcluded check) rather than walking ~/.claude/projects
// directly: if a user's sync_paths narrows or omits "projects" entirely, a
// local transcript under it is never synced, so its Desktop pointer must not
// be treated as eligible either. isExcluded must be the caller's own
// direction-appropriate check (isPushExcluded for pushCCDSessions,
// isPullExcluded for pullCCDSessions) — a transcript excluded only in one
// direction (e.g. push_exclude/pull_exclude, not the shared Exclude list)
// must not be treated as eligible for that same direction's CCD pointer
// either, or this reintroduces the exact dangling-pointer problem this
// filter exists to prevent.
func (s *Syncer) ccdSyncedSessionIDs(isExcluded func(string) bool) map[string]bool {
	ids := make(map[string]bool)
	localFiles, err := GetLocalFiles(s.claudeDir, s.syncPaths(), isExcluded)
	if err != nil {
		return ids
	}
	for relPath := range localFiles {
		if !strings.HasPrefix(relPath, "projects/") || !strings.HasSuffix(relPath, ".jsonl") {
			continue
		}
		ids[strings.TrimSuffix(path.Base(relPath), ".jsonl")] = true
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

// ccdAllLocalRecordPaths returns every local_*.json record file under every
// install/org directory in ccdDir — unlike ccdLocalRecords, it does not
// collapse duplicates across reinstalls down to one LWW winner.
// ForgetCCDSession needs every copy: a stale loser left behind by an old
// reinstall is otherwise never removed, and can resurrect a "forgotten"
// record if a later push happens to select it as that key's winner.
func ccdAllLocalRecordPaths(ccdDir string) ([]string, error) {
	var paths []string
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
				paths = append(paths, filepath.Join(ccdDir, inst.Name(), org.Name(), f.Name()))
			}
		}
	}
	return paths, nil
}

// ccdRecordSessionIDs extracts a session record's own sessionId and
// cliSessionId, or two empty strings if data isn't a valid record.
func ccdRecordSessionIDs(data []byte) (sessionID, cliSessionID string) {
	var m struct {
		SessionID    string `json:"sessionId"`
		CLISessionID string `json:"cliSessionId"`
	}
	if json.Unmarshal(data, &m) != nil {
		return "", ""
	}
	return m.SessionID, m.CLISessionID
}

// purgeTombstonedLocalRecords removes every local record file under ccdDir
// (every install directory, not just the LWW-deduped winner) whose own
// sessionId or cliSessionId has been permanently forgotten. A no-op when
// tombstoned is empty, so callers can pass it unconditionally.
func purgeTombstonedLocalRecords(ccdDir string, tombstoned map[string]bool) {
	if len(tombstoned) == 0 {
		return
	}
	allPaths, err := ccdAllLocalRecordPaths(ccdDir)
	if err != nil {
		return
	}
	for _, path := range allPaths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		sessionID, cliSessionID := ccdRecordSessionIDs(raw)
		if tombstoned[sessionID] || tombstoned[cliSessionID] {
			_ = os.Remove(path)
		}
	}
}

// ccdTombstonedIDs lists every id ForgetCCDSession has permanently removed.
// A listing failure degrades to "no tombstones this cycle" rather than
// blocking push or pull — the same best-effort convention as
// ccdLocalRecords.
func (s *Syncer) ccdTombstonedIDs(ctx context.Context) (map[string]bool, error) {
	ids := make(map[string]bool)
	objects, err := s.storage.List(ctx, CCDTombstonesPrefix)
	if err != nil {
		// Unlike ccdLocalRecords' best-effort convention, this must fail
		// closed: silently treating a transient listing failure as "no
		// tombstones" would let a machine that can't reach the tombstone
		// list immediately re-upload or re-materialize a record
		// ForgetCCDSession just permanently removed, breaking the
		// documented guarantee.
		return nil, fmt.Errorf("listing desktop session tombstones: %w", err)
	}
	for _, obj := range objects {
		if id := strings.TrimPrefix(obj.Key, CCDTombstonesPrefix); id != "" {
			ids[id] = true
		}
	}
	return ids, nil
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

	// Fail closed rather than treat a listing failure as "no tombstones":
	// otherwise a transient error here would let this push resurrect a
	// record ForgetCCDSession already removed.
	tombstoned, err := s.ccdTombstonedIDs(ctx)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("ccd sessions: %w", err))
		return
	}

	// Clean up any local copy of a record someone has permanently forgotten
	// (see ForgetCCDSession) before uploading anything — otherwise a stale
	// straggler left on this machine (possibly in an install directory
	// ccdLocalRecords wouldn't even pick as the LWW winner) would resurrect
	// the record in the bucket for every machine.
	purgeTombstonedLocalRecords(ccdDir, tombstoned)

	records, err := ccdLocalRecords(ccdDir)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("ccd sessions: %w", err))
		return
	}
	syncedIDs := s.ccdSyncedSessionIDs(s.isPushExcluded)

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
		// Checked again here, not just by the purge pass above: if removing
		// this exact file failed there (Desktop still had it open, a
		// permissions hiccup, anything), it would otherwise still be
		// sitting on disk right now and get uploaded, resurrecting the
		// very record just forgotten.
		if sessionID, cliSessionID := ccdRecordSessionIDs(raw); tombstoned[sessionID] || tombstoned[cliSessionID] {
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
	syncedIDs := s.ccdSyncedSessionIDs(s.isPullExcluded)

	// Fail closed rather than treat a listing failure as "no tombstones":
	// otherwise a transient error here would let this pull re-materialize
	// a record ForgetCCDSession already removed.
	tombstoned, err := s.ccdTombstonedIDs(ctx)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("ccd sessions: %w", err))
		return
	}

	// A machine that only ever pulls (never pushes) would otherwise never
	// notice a forgotten record once its remote object is gone — the loop
	// below only revisits ids that still have a remote object to iterate.
	// Purge local stragglers directly, the same way push does.
	purgeTombstonedLocalRecords(ccdDir, tombstoned)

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

		// The cached-state skip only makes sense while the local pointer it
		// describes still exists: if Desktop (or the user) removed it since
		// the last pull, LastModified staying behind st.Uploaded would make
		// every future pull skip restoring it forever, even though the
		// remote object the sidebar entry depends on is still there.
		dest := filepath.Join(installDir, org, name)
		if _, statErr := os.Stat(dest); statErr == nil {
			if st := s.state.GetFile(obj.Key); st != nil && !obj.LastModified.After(st.Uploaded) {
				continue
			}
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
		// A record someone has permanently forgotten (see ForgetCCDSession)
		// must not be resurrected here: delete this machine's local copy if
		// it has one, and delete the remote object too, in case it only
		// exists because another machine pushed a stale local copy after
		// the forget but before it ever pulled the tombstone.
		if sessionID, cliSessionID := ccdRecordSessionIDs(remote); tombstoned[sessionID] || tombstoned[cliSessionID] {
			_ = os.Remove(dest)
			_ = s.storage.Delete(ctx, obj.Key)
			s.state.RemoveFile(obj.Key)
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
