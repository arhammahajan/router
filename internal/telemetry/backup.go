package telemetry

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

const (
	backupFilePrefix = "telemetry-backup-"
	backupFileSuffix = ".db"
	// backupPartial marks a backup still being written. A process killed
	// midway must not leave a file that counts as a backup.
	backupPartial = ".partial"
	// backupCheckEvery is how often the scheduler looks for a due backup, and
	// how soon after startup it first looks.
	backupCheckEvery = time.Minute
	// backupRetryAfter spaces attempts after a failed one.
	backupRetryAfter = 15 * time.Minute
)

// BackupInfo describes one rotated SQLite backup file.
type BackupInfo struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt int64  `json:"created_at"` // unix milliseconds UTC
}

// BackupStatus reports the backup manager's configuration, latest run outcome,
// and currently retained backup files.
type BackupStatus struct {
	Dir           string       `json:"dir"`
	IntervalHours int          `json:"interval_hours"`
	Keep          int          `json:"keep"`
	LastBackupTS  int64        `json:"last_backup_ts"`
	LastError     string       `json:"last_error,omitempty"`
	Backups       []BackupInfo `json:"backups"`
}

// BackupStore is the minimal SQLite store contract needed by BackupManager.
// *Store satisfies this interface via VACUUM INTO.
type BackupStore interface {
	BackupTo(ctx context.Context, destPath string) error
}

// BackupManager creates, rotates, lists, validates, and optionally schedules
// consistent online SQLite backups.
type BackupManager struct {
	store         BackupStore
	dir           string
	intervalHours int
	interval      time.Duration
	checkEvery    time.Duration
	keep          int

	runMu     sync.Mutex // serializes backup creation + rotation
	lastStamp string
	lastSeq   int

	mu           sync.RWMutex
	lastBackupTS int64
	lastError    string

	lifeMu  sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewBackupManager constructs a BackupManager for store/dbPath using cfg.
// If cfg.BackupDir is empty, backups default to <dir(dbPath)>/backups.
// If cfg.BackupKeep <= 0, keep defaults to 7.
func NewBackupManager(store BackupStore, dbPath string, cfg *config.TelemetryConfig) *BackupManager {
	dir := ""
	intervalHours := 0
	keep := config.DefaultTelemetryBackupKeep
	if cfg != nil {
		dir = strings.TrimSpace(cfg.BackupDir)
		if cfg.BackupIntervalHours > 0 {
			intervalHours = cfg.BackupIntervalHours
		}
		if cfg.BackupKeep > 0 {
			keep = cfg.BackupKeep
		}
	}
	if dir == "" {
		baseDir := filepath.Dir(dbPath)
		if baseDir == "" {
			baseDir = "."
		}
		dir = filepath.Join(baseDir, "backups")
	}
	return &BackupManager{
		store:         store,
		dir:           filepath.Clean(dir),
		intervalHours: intervalHours,
		interval:      time.Duration(intervalHours) * time.Hour,
		checkEvery:    backupCheckEvery,
		keep:          keep,
	}
}

// RunBackup creates a new timestamped backup file via store.BackupTo, rotates
// older telemetry-backup-*.db files beyond keep, and returns the new BackupInfo.
func (m *BackupManager) RunBackup(ctx context.Context) (BackupInfo, error) {
	if m == nil {
		return BackupInfo{}, fmt.Errorf("backup manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.runMu.Lock()
	defer m.runMu.Unlock()

	if m.store == nil {
		err := fmt.Errorf("backup store is nil")
		m.recordError(err)
		return BackupInfo{}, err
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		m.recordError(err)
		return BackupInfo{}, fmt.Errorf("backup mkdir: %w", err)
	}

	now := time.Now().UTC()
	name, destPath, err := m.nextBackupPath(now)
	if err != nil {
		m.recordError(err)
		return BackupInfo{}, err
	}

	partial := destPath + backupPartial
	m.removePartials()
	err = m.store.BackupTo(ctx, partial)
	if err == nil {
		err = os.Rename(partial, destPath)
	}
	if err != nil {
		_ = os.Remove(partial)
		m.recordError(err)
		return BackupInfo{}, fmt.Errorf("backup write: %w", err)
	}

	fi, err := os.Stat(destPath)
	if err != nil {
		m.recordError(err)
		return BackupInfo{}, fmt.Errorf("backup stat: %w", err)
	}
	info := BackupInfo{
		Name:      name,
		SizeBytes: fi.Size(),
		CreatedAt: fi.ModTime().UTC().UnixMilli(),
	}

	if err := m.rotateLocked(); err != nil {
		// Backup succeeded, but record rotation error in status for visibility.
		m.mu.Lock()
		m.lastBackupTS = info.CreatedAt
		m.lastError = err.Error()
		m.mu.Unlock()
		return info, nil
	}

	m.mu.Lock()
	m.lastBackupTS = info.CreatedAt
	m.lastError = ""
	m.mu.Unlock()
	return info, nil
}

// removePartials deletes what interrupted backups left behind.
func (m *BackupManager) removePartials() {
	left, _ := filepath.Glob(filepath.Join(m.dir, backupFilePrefix+"*"+backupFileSuffix+backupPartial+"*"))
	for _, f := range left {
		_ = os.Remove(f)
	}
}

func (m *BackupManager) recordError(err error) {
	m.mu.Lock()
	m.lastError = err.Error()
	m.mu.Unlock()
}

func (m *BackupManager) nextBackupPath(now time.Time) (string, string, error) {
	stamp := now.UTC().Format("20060102-150405")
	startSeq := 0
	if stamp == m.lastStamp {
		startSeq = m.lastSeq + 1
	}
	for n := startSeq; n <= 10000; n++ {
		var name string
		if n == 0 {
			name = backupFilePrefix + stamp + backupFileSuffix
		} else {
			name = fmt.Sprintf("%s%s-%d%s", backupFilePrefix, stamp, n, backupFileSuffix)
		}
		dest := filepath.Join(m.dir, name)
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			m.lastStamp = stamp
			m.lastSeq = n
			return name, dest, nil
		}
	}
	return "", "", fmt.Errorf("too many backup filename collisions for %s", stamp)
}

type backupFileEntry struct {
	info      BackupInfo
	modNano   int64
	baseStem  string
	collision int
}

func (m *BackupManager) listEntries() ([]backupFileEntry, error) {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []backupFileEntry{}, nil
		}
		return nil, err
	}
	out := make([]backupFileEntry, 0, len(entries))
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !isValidBackupFilename(name) {
			continue
		}
		fi, err := de.Info()
		if err != nil {
			continue
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		stem, seq := splitBackupNameOrder(name)
		out = append(out, backupFileEntry{
			info: BackupInfo{
				Name:      name,
				SizeBytes: fi.Size(),
				CreatedAt: fi.ModTime().UTC().UnixMilli(),
			},
			modNano:   fi.ModTime().UTC().UnixNano(),
			baseStem:  stem,
			collision: seq,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].modNano != out[j].modNano {
			return out[i].modNano > out[j].modNano
		}
		if out[i].baseStem != out[j].baseStem {
			return out[i].baseStem > out[j].baseStem
		}
		if out[i].collision != out[j].collision {
			return out[i].collision > out[j].collision
		}
		return out[i].info.Name > out[j].info.Name
	})
	return out, nil
}

func (m *BackupManager) rotateLocked() error {
	if m.keep <= 0 {
		return nil
	}
	entries, err := m.listEntries()
	if err != nil {
		return err
	}
	var firstErr error
	for i := m.keep; i < len(entries); i++ {
		if err := os.Remove(filepath.Join(m.dir, entries[i].info.Name)); err != nil && !os.IsNotExist(err) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// ListBackups returns all telemetry-backup-*.db files in the backup directory,
// sorted newest-first.
func (m *BackupManager) ListBackups() ([]BackupInfo, error) {
	if m == nil {
		return []BackupInfo{}, nil
	}
	entries, err := m.listEntries()
	if err != nil {
		return nil, err
	}
	out := make([]BackupInfo, len(entries))
	for i, e := range entries {
		out[i] = e.info
	}
	return out, nil
}

// ResolveBackupPath strictly validates that name is a safe telemetry-backup-*.db
// basename without path traversal and verifies the file exists in the backup dir.
func (m *BackupManager) ResolveBackupPath(name string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("backup manager is nil")
	}
	if !isValidBackupFilename(name) {
		return "", fmt.Errorf("invalid backup filename %q", name)
	}
	full := filepath.Join(m.dir, name)
	cleanDir := filepath.Clean(m.dir)
	cleanFull := filepath.Clean(full)
	if filepath.Dir(cleanFull) != cleanDir {
		return "", fmt.Errorf("invalid backup path %q", name)
	}
	fi, err := os.Stat(cleanFull)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("backup %q is not a regular file", name)
	}
	return cleanFull, nil
}

// Status returns the current BackupStatus including all retained backups.
func (m *BackupManager) Status() BackupStatus {
	if m == nil {
		return BackupStatus{Backups: []BackupInfo{}}
	}
	m.mu.RLock()
	lastTS := m.lastBackupTS
	lastErr := m.lastError
	m.mu.RUnlock()

	backups, err := m.ListBackups()
	if err != nil {
		if lastErr == "" {
			lastErr = err.Error()
		}
		backups = []BackupInfo{}
	}
	if lastTS == 0 && len(backups) > 0 {
		lastTS = backups[0].CreatedAt // made before this process started
	}
	return BackupStatus{
		Dir:           m.dir,
		IntervalHours: m.intervalHours,
		Keep:          m.keep,
		LastBackupTS:  lastTS,
		LastError:     lastErr,
		Backups:       backups,
	}
}

// due reports whether the newest backup is at least one interval old. It reads
// the files, so restarts and sleep do not postpone a backup, and a manual
// backup counts. Files dated in the future (a corrected clock) are ignored.
func (m *BackupManager) due(now time.Time) bool {
	backups, err := m.ListBackups()
	if err != nil {
		return true // let RunBackup report what is wrong
	}
	for _, b := range backups {
		if made := time.UnixMilli(b.CreatedAt); !made.After(now) {
			return now.Sub(made) >= m.interval
		}
	}
	return true
}

// Start begins periodic backups if IntervalHours > 0. An overdue backup runs
// shortly after startup. Safe to call multiple times; subsequent calls while
// running are no-ops.
func (m *BackupManager) Start(ctx context.Context) {
	if m == nil || m.intervalHours <= 0 || m.interval <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.lifeMu.Lock()
	if m.started {
		m.lifeMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.started = true
	m.wg.Add(1)
	m.lifeMu.Unlock()

	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(m.checkEvery)
		defer ticker.Stop()
		var retryAt time.Time
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			}
			if now := time.Now(); now.Before(retryAt) || !m.due(now) {
				continue
			}
			if _, err := m.RunBackup(runCtx); err != nil && runCtx.Err() == nil {
				log.Printf("telemetry backup failed: %v", err)
				retryAt = time.Now().Add(backupRetryAfter)
			}
		}
	}()
}

// Stop halts the periodic backup loop and waits for it to exit. Safe to call
// multiple times or when never started.
func (m *BackupManager) Stop() {
	if m == nil {
		return
	}
	m.lifeMu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.started = false
	m.lifeMu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func isValidBackupFilename(name string) bool {
	if name == "" {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	if filepath.Base(name) != name {
		return false
	}
	if !strings.HasPrefix(name, backupFilePrefix) || !strings.HasSuffix(name, backupFileSuffix) {
		return false
	}
	middle := name[len(backupFilePrefix) : len(name)-len(backupFileSuffix)]
	if len(middle) == 0 {
		return false
	}
	for i := 0; i < len(middle); i++ {
		c := middle[i]
		isAlphaNum := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// splitBackupNameOrder splits "telemetry-backup-20261220-150405-2.db" into
// ("20261220-150405", 2) so same-second collision suffixes sort numerically.
func splitBackupNameOrder(name string) (string, int) {
	middle := strings.TrimSuffix(strings.TrimPrefix(name, backupFilePrefix), backupFileSuffix)
	// Standard format is YYYYMMDD-HHMMSS (len 15) optionally followed by -N.
	if len(middle) > 16 && middle[15] == '-' {
		if seq, err := strconv.Atoi(middle[16:]); err == nil && seq >= 0 {
			return middle[:15], seq
		}
	}
	return middle, 0
}
