package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tawanorg/claude-sync/internal/storage"
)

// readCCDRecordIfExists returns "" instead of failing the test when the
// record is absent, for assertions that specifically expect it to be gone.
func readCCDRecordIfExists(ccdDir, installID, name string) string {
	data, err := os.ReadFile(filepath.Join(ccdDir, installID, testOrg, name))
	if err != nil {
		return ""
	}
	return string(data)
}

func TestForgetCCDSession_RemovesLocalAndRemote(t *testing.T) {
	store := newMockStorage()
	machine, ccdDir := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	rec := ccdRecord("local_abc", "Prod cutover", 1000)
	writeCCDRecord(t, ccdDir, "install-aaa", "local_abc.json", rec)
	writeFile(t, machine.claudeDir, "CLAUDE.md", "# a")

	if _, err := machine.syncer.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	result, err := machine.syncer.ForgetCCDSession(ctx, "local_abc")
	if err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}
	if len(result.RemovedRemoteKeys) != 1 {
		t.Errorf("RemovedRemoteKeys = %v, want 1 entry", result.RemovedRemoteKeys)
	}
	if len(result.RemovedLocalPaths) != 1 {
		t.Errorf("RemovedLocalPaths = %v, want 1 entry", result.RemovedLocalPaths)
	}

	// Local file must actually be gone.
	if _, err := os.Stat(result.RemovedLocalPaths[0]); !os.IsNotExist(err) {
		t.Errorf("local file still exists: %v", err)
	}

	// A subsequent pull on a fresh machine must not resurrect it — the
	// entire point of this command over just deleting the local file.
	other, ccdOther := newCCDMachine(t, store, "install-bbb")
	writeFile(t, other.claudeDir, "CLAUDE.md", "# b")
	if _, err := other.syncer.Pull(ctx); err != nil {
		t.Fatalf("pull on other machine: %v", err)
	}
	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got != "" {
		t.Errorf("forgotten record resurrected on another machine's pull: %s", got)
	}
}

func TestForgetCCDSession_MatchesByCLISessionID(t *testing.T) {
	store := newMockStorage()
	machine, ccdDir := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	rec := ccdRecord("local_abc", "Prod cutover", 1000) // cliSessionId is the fixed 11111111-... in ccdRecord
	writeCCDRecord(t, ccdDir, "install-aaa", "local_abc.json", rec)
	writeFile(t, machine.claudeDir, "CLAUDE.md", "# a")
	if _, err := machine.syncer.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	result, err := machine.syncer.ForgetCCDSession(ctx, "11111111-2222-4333-8444-555555555555")
	if err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}
	if len(result.RemovedRemoteKeys) != 1 || len(result.RemovedLocalPaths) != 1 {
		t.Errorf("result = %+v, want 1 remote + 1 local removed", result)
	}
}

func TestForgetCCDSession_NoMatchIsNotAnError(t *testing.T) {
	store := newMockStorage()
	machine, _ := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	result, err := machine.syncer.ForgetCCDSession(ctx, "does-not-exist")
	if err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}
	if len(result.RemovedRemoteKeys) != 0 || len(result.RemovedLocalPaths) != 0 {
		t.Errorf("result = %+v, want nothing removed", result)
	}
}

func TestForgetCCDSession_LeavesOtherRecordsAlone(t *testing.T) {
	store := newMockStorage()
	machine, ccdDir := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	writeCCDRecord(t, ccdDir, "install-aaa", "local_target.json", ccdRecord("local_target", "Forget me", 1000))
	writeCCDRecord(t, ccdDir, "install-aaa", "local_keep.json", ccdRecord("local_keep", "Keep me", 2000))
	writeFile(t, machine.claudeDir, "CLAUDE.md", "# a")
	if _, err := machine.syncer.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	if _, err := machine.syncer.ForgetCCDSession(ctx, "local_target"); err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}

	if got := readCCDRecordIfExists(ccdDir, "install-aaa", "local_target.json"); got != "" {
		t.Errorf("target record still present: %s", got)
	}
	if got := readCCDRecordIfExists(ccdDir, "install-aaa", "local_keep.json"); got == "" {
		t.Error("unrelated record was removed too")
	}
}

// Forgetting a record must remove every copy on this machine, not just the
// LWW-deduped winner ccdLocalRecords would pick — a stale loser left behind
// by an old reinstall could otherwise resurrect the record on a later push.
func TestForgetCCDSession_RemovesEveryInstallDirCopy(t *testing.T) {
	store := newMockStorage()
	machine, ccdDir := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	if err := os.MkdirAll(filepath.Join(ccdDir, "install-zzz", testOrg), 0700); err != nil {
		t.Fatal(err)
	}
	writeCCDRecord(t, ccdDir, "install-aaa", "local_abc.json", ccdRecord("local_abc", "newest", 2000))
	writeCCDRecord(t, ccdDir, "install-zzz", "local_abc.json", ccdRecord("local_abc", "stale", 1000))

	result, err := machine.syncer.ForgetCCDSession(ctx, "local_abc")
	if err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}
	if len(result.RemovedLocalPaths) != 2 {
		t.Errorf("RemovedLocalPaths = %v, want both install-dir copies removed", result.RemovedLocalPaths)
	}
	if got := readCCDRecordIfExists(ccdDir, "install-aaa", "local_abc.json"); got != "" {
		t.Errorf("winning copy still present: %s", got)
	}
	if got := readCCDRecordIfExists(ccdDir, "install-zzz", "local_abc.json"); got != "" {
		t.Errorf("stale install-dir copy still present: %s", got)
	}
}

// Forgetting a record on one machine must propagate to another machine that
// already pulled a copy before the forget happened: its next push must
// delete its own stale local copy instead of resurrecting the record in the
// bucket.
func TestForgetCCDSession_PropagatesToMachineWithExistingLocalCopy(t *testing.T) {
	store := newMockStorage()
	owner, ccdOwner := newCCDMachine(t, store, "install-aaa")
	other, ccdOther := newCCDMachine(t, store, "install-bbb")
	ctx := context.Background()

	writeCCDRecord(t, ccdOwner, "install-aaa", "local_abc.json", ccdRecord("local_abc", "Prod cutover", 1000))
	writeFile(t, owner.claudeDir, "CLAUDE.md", "# a")
	if _, err := owner.syncer.Push(ctx); err != nil {
		t.Fatalf("owner push: %v", err)
	}

	writeFile(t, other.claudeDir, "CLAUDE.md", "# b")
	if _, err := other.syncer.Pull(ctx); err != nil {
		t.Fatalf("other pull: %v", err)
	}
	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got == "" {
		t.Fatal("test setup is wrong: other machine never received the record")
	}

	if _, err := owner.syncer.ForgetCCDSession(ctx, "local_abc"); err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}

	// The other machine hasn't synced since the forget, so its stale local
	// copy is still sitting there — this is the gap a tombstone has to close.
	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got == "" {
		t.Fatal("test setup is wrong: local copy should still exist before the other machine syncs again")
	}

	if _, err := other.syncer.Push(ctx); err != nil {
		t.Fatalf("other push: %v", err)
	}

	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got != "" {
		t.Errorf("stale local copy was not cleaned up after the forget propagated: %s", got)
	}
	if _, err := store.Head(ctx, CCDSessionsPrefix+testOrg+"/local_abc.json"); err == nil {
		t.Error("the forgotten record was resurrected in the bucket")
	}
}

// Same propagation, but via the other machine pulling instead of pushing —
// pull must also notice the tombstone and clean up its own local copy, even
// though the remote object is already gone by the time it looks.
func TestForgetCCDSession_PropagatesOnPullToo(t *testing.T) {
	store := newMockStorage()
	owner, ccdOwner := newCCDMachine(t, store, "install-aaa")
	other, ccdOther := newCCDMachine(t, store, "install-bbb")
	ctx := context.Background()

	writeCCDRecord(t, ccdOwner, "install-aaa", "local_abc.json", ccdRecord("local_abc", "Prod cutover", 1000))
	writeFile(t, owner.claudeDir, "CLAUDE.md", "# a")
	if _, err := owner.syncer.Push(ctx); err != nil {
		t.Fatalf("owner push: %v", err)
	}

	writeFile(t, other.claudeDir, "CLAUDE.md", "# b")
	if _, err := other.syncer.Pull(ctx); err != nil {
		t.Fatalf("other pull: %v", err)
	}

	if _, err := owner.syncer.ForgetCCDSession(ctx, "local_abc"); err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}

	if _, err := other.syncer.Pull(ctx); err != nil {
		t.Fatalf("other pull after forget: %v", err)
	}

	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got != "" {
		t.Errorf("stale local copy was not cleaned up by pull after the forget propagated: %s", got)
	}
}

// If removing a tombstoned local file fails (Desktop still has it open, a
// permissions hiccup, anything), push must still skip uploading it: the
// upload path checks the tombstone directly, not just whether the earlier
// cleanup pass happened to succeed.
func TestPushSkipsTombstonedRecordEvenWhenLocalCleanupFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory permissions can't block os.Remove")
	}
	store := newMockStorage()
	owner, ccdOwner := newCCDMachine(t, store, "install-aaa")
	other, ccdOther := newCCDMachine(t, store, "install-bbb")
	ctx := context.Background()

	writeCCDRecord(t, ccdOwner, "install-aaa", "local_abc.json", ccdRecord("local_abc", "Prod cutover", 1000))
	writeFile(t, owner.claudeDir, "CLAUDE.md", "# a")
	if _, err := owner.syncer.Push(ctx); err != nil {
		t.Fatalf("owner push: %v", err)
	}

	writeFile(t, other.claudeDir, "CLAUDE.md", "# b")
	if _, err := other.syncer.Pull(ctx); err != nil {
		t.Fatalf("other pull: %v", err)
	}
	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got == "" {
		t.Fatal("test setup is wrong: other machine never received the record")
	}

	if _, err := owner.syncer.ForgetCCDSession(ctx, "local_abc"); err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}

	// Make the containing directory read-only so os.Remove fails during the
	// cleanup pass, simulating Desktop still holding the file open.
	recordDir := filepath.Join(ccdOther, "install-bbb", testOrg)
	if err := os.Chmod(recordDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(recordDir, 0700) })

	if _, err := other.syncer.Push(ctx); err != nil {
		t.Fatalf("other push: %v", err)
	}

	if _, err := store.Head(ctx, CCDSessionsPrefix+testOrg+"/local_abc.json"); err == nil {
		t.Error("the forgotten record was resurrected in the bucket despite local cleanup failing")
	}
}

// listFailingStorage fails List for one specific prefix, simulating a
// transient failure isolated to that listing while everything else works.
type listFailingStorage struct {
	*mockStorage
	failPrefix string
}

func (l *listFailingStorage) List(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	if prefix == l.failPrefix {
		return nil, fmt.Errorf("simulated transient listing failure")
	}
	return l.mockStorage.List(ctx, prefix)
}

// A transient failure listing tombstones must fail the CCD sync closed —
// report an error and skip syncing CCD records this cycle — rather than
// silently treat it as "no tombstones" and let a stale local copy of a
// forgotten record resurrect it in the bucket.
func TestPushFailsClosedWhenTombstoneListingFails(t *testing.T) {
	store := newMockStorage()
	owner, ccdOwner := newCCDMachine(t, store, "install-aaa")
	other, ccdOther := newCCDMachine(t, store, "install-bbb")
	ctx := context.Background()

	writeCCDRecord(t, ccdOwner, "install-aaa", "local_abc.json", ccdRecord("local_abc", "Prod cutover", 1000))
	writeFile(t, owner.claudeDir, "CLAUDE.md", "# a")
	if _, err := owner.syncer.Push(ctx); err != nil {
		t.Fatalf("owner push: %v", err)
	}

	writeFile(t, other.claudeDir, "CLAUDE.md", "# b")
	if _, err := other.syncer.Pull(ctx); err != nil {
		t.Fatalf("other pull: %v", err)
	}
	if got := readCCDRecordIfExists(ccdOther, "install-bbb", "local_abc.json"); got == "" {
		t.Fatal("test setup is wrong: other machine never received the record")
	}

	if _, err := owner.syncer.ForgetCCDSession(ctx, "local_abc"); err != nil {
		t.Fatalf("ForgetCCDSession: %v", err)
	}

	other.syncer.storage = &listFailingStorage{mockStorage: store, failPrefix: CCDTombstonesPrefix}

	result, err := other.syncer.Push(ctx)
	if err != nil {
		t.Fatalf("Push itself should not fail, only report the CCD sync error: %v", err)
	}
	if len(result.Errors) == 0 {
		t.Error("expected the tombstone listing failure to be reported as an error")
	}
	if _, err := store.Head(ctx, CCDSessionsPrefix+testOrg+"/local_abc.json"); err == nil {
		t.Error("the forgotten record was resurrected in the bucket when tombstone listing failed")
	}
}

// deleteBatchFailingStorage fails DeleteBatch unconditionally, simulating a
// remote-delete failure partway through ForgetCCDSession.
type deleteBatchFailingStorage struct {
	*mockStorage
}

func (d *deleteBatchFailingStorage) DeleteBatch(ctx context.Context, keys []string) error {
	return fmt.Errorf("simulated transient delete failure")
}

// If the remote delete fails after the tombstone is already published, the
// tombstone must still be in place — a later push from any machine (this
// one included, once it retries) still can't resurrect the record, even
// though this call's own remote/local cleanup didn't fully complete.
func TestForgetCCDSession_TombstonePublishedBeforeDeleteFailure(t *testing.T) {
	store := newMockStorage()
	machine, ccdDir := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	writeCCDRecord(t, ccdDir, "install-aaa", "local_abc.json", ccdRecord("local_abc", "Prod cutover", 1000))
	writeFile(t, machine.claudeDir, "CLAUDE.md", "# a")
	if _, err := machine.syncer.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	machine.syncer.storage = &deleteBatchFailingStorage{mockStorage: store}
	if _, err := machine.syncer.ForgetCCDSession(ctx, "local_abc"); err == nil {
		t.Fatal("expected the simulated delete failure to propagate")
	}

	tombstoned, err := machine.syncer.ccdTombstonedIDs(ctx)
	if err != nil {
		t.Fatalf("ccdTombstonedIDs: %v", err)
	}
	if !tombstoned["local_abc"] {
		t.Error("tombstone was not published before the failed delete — a later push could still resurrect this record")
	}
}

func TestForgetCCDSession_EmptyIDIsError(t *testing.T) {
	store := newMockStorage()
	machine, _ := newCCDMachine(t, store, "install-aaa")
	ctx := context.Background()

	if _, err := machine.syncer.ForgetCCDSession(ctx, "   "); err == nil {
		t.Error("expected an error for an empty/whitespace session id")
	}
}
