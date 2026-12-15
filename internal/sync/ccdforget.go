package sync

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// ForgetCCDSessionResult describes what a forget operation removed.
type ForgetCCDSessionResult struct {
	RemovedRemoteKeys []string
	RemovedLocalPaths []string
}

// ccdRecordMatches reports whether a session record's own sessionId or
// cliSessionId equals id.
func ccdRecordMatches(data []byte, id string) bool {
	sessionID, cliSessionID := ccdRecordSessionIDs(data)
	return sessionID == id || cliSessionID == id
}

// ForgetCCDSession permanently removes every Desktop session pointer record
// matching id — either a record's own sessionId (e.g. "local_<uuid>") or its
// cliSessionId — locally (every install directory in this machine's own
// session store, not just the LWW-deduped copy), from remote, and from every
// other machine that syncs this bucket: a tombstone recorded here (see
// CCDTombstonesPrefix) makes every other machine's next push delete its own
// stale local copy instead of re-uploading it, and every pull delete a
// resurrected remote copy instead of re-materializing it. id must match
// exactly; there is no partial or fuzzy matching, so a caller can't
// accidentally forget more than one unrelated record.
//
// CCD records are deliberately "only grows" through ordinary push/pull (see
// pushCCDSessions / pullCCDSessions): neither deletes one just because a
// local copy disappeared, precisely so a session doesn't vanish from a
// device's sidebar just because another device's file briefly went missing.
// That means a genuinely broken record — an orphaned fork with no
// cliSessionId, a duplicate left over from before a project moved, or
// anything else you actually want gone — needs this explicit, opt-in escape
// hatch instead. It does not touch the underlying conversation transcript
// under ~/.claude/projects, only the Desktop-visible pointer; the transcript
// has its own deletion path (delete the local file, then push).
func (s *Syncer) ForgetCCDSession(ctx context.Context, id string) (*ForgetCCDSessionResult, error) {
	result := &ForgetCCDSessionResult{}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("session id required")
	}
	if !ccdSafeSegment(id) {
		return nil, fmt.Errorf("invalid session id %q", id)
	}

	// Tombstone first, before any destructive cleanup: if DeleteBatch, the
	// local removal below, or this machine simply crashes partway through
	// fails after the remote/local copies are already gone but before a
	// tombstone exists, another machine could push its own stale local
	// copy during that gap and resurrect the record with nothing left to
	// block it. Publishing the tombstone up front keeps every later step
	// here merely a (retryable) cleanup of copies the tombstone has
	// already made harmless.
	if err := s.uploadEncoded(ctx, CCDTombstonesPrefix+id, []byte("{}")); err != nil {
		return nil, fmt.Errorf("failed to record tombstone: %w", err)
	}

	// Remote: list every record under the prefix and match by content, since
	// the id a caller has (sessionId or cliSessionId) isn't derivable from
	// the remote key alone (the key is org-id/filename).
	objects, err := s.storage.List(ctx, CCDSessionsPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to list desktop session records: %w", err)
	}
	var toDelete []string
	for _, obj := range objects {
		data, err := s.fetchDecoded(ctx, obj.Key, obj.Key)
		if err != nil {
			// A record this device can't decrypt/decompress can't be
			// matched; skip rather than fail the whole operation over one
			// unrelated bad record.
			continue
		}
		if ccdRecordMatches(data, id) {
			toDelete = append(toDelete, obj.Key)
		}
	}
	if len(toDelete) > 0 {
		if err := s.storage.DeleteBatch(ctx, toDelete); err != nil {
			return nil, fmt.Errorf("failed to delete desktop session records: %w", err)
		}
		for _, key := range toDelete {
			s.state.RemoveFile(key)
		}
		result.RemovedRemoteKeys = toDelete
	}

	// Local: every install/org directory in this machine's own store, not
	// just the LWW-deduped winner — a stale loser left behind by an old
	// reinstall must also go, or a later push could select it and
	// resurrect the record.
	if ccdDir := s.ccdSessionsDir(); ccdDir != "" {
		if paths, err := ccdAllLocalRecordPaths(ccdDir); err == nil {
			for _, path := range paths {
				raw, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				if ccdRecordMatches(raw, id) {
					if err := os.Remove(path); err == nil {
						result.RemovedLocalPaths = append(result.RemovedLocalPaths, path)
					}
				}
			}
		}
	}

	if err := s.state.Save(); err != nil {
		return result, fmt.Errorf("failed to save state: %w", err)
	}

	return result, nil
}
