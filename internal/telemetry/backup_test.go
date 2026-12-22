package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

type fakeBackupStore struct {
	calls atomic.Int32
	fail  bool
}

func (f *fakeBackupStore) BackupTo(_ context.Context, destPath string) error {
	f.calls.Add(1)
	if f.fail {
		return errors.New("disk full")
	}
	return os.WriteFile(destPath, []byte("sqlite-backup-payload"), 0o600)
}

func TestNewBackupManagerDefaults(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sub", "telemetry.db")

	bm := NewBackupManager(&fakeBackupStore{}, dbPath, &config.TelemetryConfig{})
	st := bm.Status()
	wantDir := filepath.Join(dir, "sub", "backups")
	if st.Dir != wantDir {
		t.Fatalf("Dir = %q, want %q", st.Dir, wantDir)
	}
	if st.Keep != 7 {
		t.Fatalf("Keep = %d, want 7", st.Keep)
	}
	if st.IntervalHours != 0 {
		t.Fatalf("IntervalHours = %d, want 0", st.IntervalHours)
	}
	if len(st.Backups) != 0 {
		t.Fatalf("expected 0 backups initially, got %d", len(st.Backups))
	}
}

func TestBackupManagerRealStoreAndRotation(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "telemetry.db")
	backupDir := filepath.Join(dir, "rotated")

	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	if err := store.InsertBatch(context.Background(), []RequestRecord{
		{
			ID:       "req-1",
			TS:       time.Now().UTC().UnixMilli(),
			Model:    "gpt-4o",
			Provider: "openai",
			Ingress:  "openai-chat",
			Upstream: "openai-chat",
			Status:   200,
		},
	}); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	// Place an unrelated file in backupDir to verify rotation/listing ignores it.
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(backupDir, "keep-me.txt")
	if err := os.WriteFile(unrelated, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	bm := NewBackupManager(store, dbPath, &config.TelemetryConfig{
		BackupDir:  backupDir,
		BackupKeep: 3,
	})

	var created []BackupInfo
	for i := 0; i < 5; i++ {
		info, err := bm.RunBackup(context.Background())
		if err != nil {
			t.Fatalf("RunBackup #%d: %v", i, err)
		}
		if !strings.HasPrefix(info.Name, "telemetry-backup-") || !strings.HasSuffix(info.Name, ".db") {
			t.Fatalf("unexpected backup name: %q", info.Name)
		}
		if info.SizeBytes <= 0 {
			t.Fatalf("expected positive backup size, got %d", info.SizeBytes)
		}
		if info.CreatedAt <= 0 {
			t.Fatalf("expected positive CreatedAt, got %d", info.CreatedAt)
		}
		created = append(created, info)
		time.Sleep(5 * time.Millisecond)
	}

	list, err := bm.ListBackups()
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 retained backups after rotation, got %d (%+v)", len(list), list)
	}
	// Newest backup should be first
	if list[0].Name != created[4].Name {
		t.Fatalf("newest backup = %q, want %q", list[0].Name, created[4].Name)
	}
	// Oldest two should have been removed
	for _, old := range created[:2] {
		if _, err := os.Stat(filepath.Join(backupDir, old.Name)); !os.IsNotExist(err) {
			t.Fatalf("expected rotated backup %q to be deleted", old.Name)
		}
	}
	// Unrelated file must still exist
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file should not be touched: %v", err)
	}

	// Verify the newest backup is a readable SQLite database
	newestPath, err := bm.ResolveBackupPath(list[0].Name)
	if err != nil {
		t.Fatalf("ResolveBackupPath: %v", err)
	}
	restored, err := OpenStore(newestPath)
	if err != nil {
		t.Fatalf("OpenStore on backup: %v", err)
	}
	_ = restored.Close()

	st := bm.Status()
	if st.LastBackupTS == 0 || st.LastError != "" || len(st.Backups) != 3 {
		t.Fatalf("unexpected Status: %+v", st)
	}
}

func TestBackupManagerResolvePathValidation(t *testing.T) {
	dir := t.TempDir()
	bm := NewBackupManager(&fakeBackupStore{}, filepath.Join(dir, "t.db"), &config.TelemetryConfig{
		BackupDir: dir,
	})

	info, err := bm.RunBackup(context.Background())
	if err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
	resolved, err := bm.ResolveBackupPath(info.Name)
	if err != nil {
		t.Fatalf("ResolveBackupPath(%q): %v", info.Name, err)
	}
	if resolved != filepath.Join(dir, info.Name) {
		t.Fatalf("resolved = %q, want %q", resolved, filepath.Join(dir, info.Name))
	}

	// Create a directory matching the naming pattern to ensure dirs are rejected
	dirNamedLikeBackup := filepath.Join(dir, "telemetry-backup-20260101-000000.db")
	if err := os.Mkdir(dirNamedLikeBackup, 0o755); err != nil {
		t.Fatal(err)
	}

	invalid := []string{
		"",
		"../telemetry-backup-20260101-000000.db",
		"sub/telemetry-backup-20260101-000000.db",
		`sub\telemetry-backup-20260101-000000.db`,
		"telemetry-backup-..db",
		"telemetry-backup-.db",
		"other-file.db",
		"telemetry-backup-20260101-000000.txt",
		"telemetry-backup-does-not-exist.db",
		"telemetry-backup-20260101-000000.db", // is a directory
	}
	for _, name := range invalid {
		if _, err := bm.ResolveBackupPath(name); err == nil {
			t.Fatalf("expected ResolveBackupPath(%q) to fail", name)
		}
	}
}

func TestBackupManagerErrorAndScheduler(t *testing.T) {
	dir := t.TempDir()
	failStore := &fakeBackupStore{fail: true}
	bmFail := NewBackupManager(failStore, filepath.Join(dir, "t.db"), &config.TelemetryConfig{
		BackupDir: filepath.Join(dir, "b1"),
	})
	if _, err := bmFail.RunBackup(context.Background()); err == nil {
		t.Fatal("expected error from failing store")
	}
	if st := bmFail.Status(); !strings.Contains(st.LastError, "disk full") {
		t.Fatalf("expected LastError to contain 'disk full', got %q", st.LastError)
	}

	// Disabled scheduler (intervalHours == 0) is a no-op
	disabledStore := &fakeBackupStore{}
	bmDisabled := NewBackupManager(disabledStore, filepath.Join(dir, "t.db"), &config.TelemetryConfig{
		BackupDir:           filepath.Join(dir, "b2"),
		BackupIntervalHours: 0,
	})
	bmDisabled.Start(context.Background())
	time.Sleep(30 * time.Millisecond)
	bmDisabled.Stop()
	bmDisabled.Stop()
	if disabledStore.calls.Load() != 0 {
		t.Fatalf("expected 0 calls when disabled, got %d", disabledStore.calls.Load())
	}

	// Enabled scheduler with fast test interval
	schedStore := &fakeBackupStore{}
	bmSched := NewBackupManager(schedStore, filepath.Join(dir, "t.db"), &config.TelemetryConfig{
		BackupDir:           filepath.Join(dir, "b3"),
		BackupIntervalHours: 1,
		BackupKeep:          2,
	})
	bmSched.interval = 20 * time.Millisecond
	bmSched.checkEvery = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bmSched.Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for schedStore.calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	bmSched.Stop()
	bmSched.Stop() // idempotent

	if schedStore.calls.Load() < 2 {
		t.Fatalf("expected >= 2 scheduled backups, got %d", schedStore.calls.Load())
	}
}

// The schedule follows the newest backup file, not process uptime.
func TestBackupSchedulerFollowsLastBackup(t *testing.T) {
	for _, tc := range []struct {
		name string
		ages []time.Duration // of existing backups; negative is in the future
		want int32
	}{
		{"none yet", nil, 1},
		{"recent", []time.Duration{23 * time.Hour, 50 * time.Hour}, 0},
		{"overdue", []time.Duration{25 * time.Hour}, 1},
		{"future file ignored, recent", []time.Duration{-48 * time.Hour, time.Hour}, 0},
		{"future file ignored, overdue", []time.Duration{-48 * time.Hour, 30 * time.Hour}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, age := range tc.ages {
				f := filepath.Join(dir, fmt.Sprintf("telemetry-backup-20260101-00000%d.db", i))
				if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				at := time.Now().Add(-age)
				if err := os.Chtimes(f, at, at); err != nil {
					t.Fatal(err)
				}
			}
			store := &fakeBackupStore{}
			m := NewBackupManager(store, "t.db", &config.TelemetryConfig{BackupDir: dir, BackupIntervalHours: 24})
			m.checkEvery = 5 * time.Millisecond
			if len(tc.ages) > 0 && m.Status().LastBackupTS == 0 {
				t.Error("status forgot the backup made before this start")
			}
			m.Start(context.Background())
			time.Sleep(120 * time.Millisecond) // many checks, at most one backup
			m.Stop()
			if got := store.calls.Load(); got != tc.want {
				t.Fatalf("backups made = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBackupSchedulerSpacesRetries(t *testing.T) {
	store := &fakeBackupStore{fail: true}
	m := NewBackupManager(store, "t.db", &config.TelemetryConfig{BackupDir: t.TempDir(), BackupIntervalHours: 24})
	m.checkEvery = 5 * time.Millisecond
	m.Start(context.Background())
	time.Sleep(80 * time.Millisecond)
	m.Stop()
	if got := store.calls.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 until the retry delay passes", got)
	}
}

// A process killed midway leaves a partial file. It is not a backup, and the
// next run clears it.
func TestBackupPartialFileIsNotABackup(t *testing.T) {
	dir := t.TempDir()
	partial := filepath.Join(dir, "telemetry-backup-20260101-000000.db"+backupPartial)
	if err := os.WriteFile(partial, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewBackupManager(&fakeBackupStore{}, "t.db", &config.TelemetryConfig{BackupDir: dir, BackupIntervalHours: 24})
	if !m.due(time.Now()) {
		t.Fatal("a partial file must not count as a backup")
	}
	if _, err := m.RunBackup(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || strings.Contains(entries[0].Name(), backupPartial) {
		t.Fatalf("files = %v (%v), want one finished backup", entries, err)
	}
}
