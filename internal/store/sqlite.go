package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"resourcebroker/internal/memorybudget"
)

//go:embed migrations/001_jobs.sql
var schema string

//go:embed migrations/002_queue.sql
var queueSchema string

//go:embed migrations/003_leases.sql
var leaseSchema string

//go:embed migrations/004_lease_events.sql
var leaseEventsSchema string

//go:embed migrations/005_group_memory.sql
var groupMemorySchema string

//go:embed migrations/006_resource_memory.sql
var resourceMemorySchema string

//go:embed migrations/007_memory_forecasts.sql
var forecastSchema string

//go:embed migrations/008_memory_retention.sql
var retentionSchema string

const currentVersion = 8
const SchemaVersion = currentVersion

// StoppedStatus never migrates or recovers an offline profile. The caller must
// hold broker.lock, including while checking reservations left after a crash.
func StoppedStatus(dir string) (schema, jobs, pending int, err error) {
	uri := url.URL{Scheme: "file", Path: filepath.Join(dir, "broker.sqlite")}
	info, err := os.Lstat(uri.Path)
	if os.IsNotExist(err) {
		return 0, 0, 0, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return 0, 0, 0, fmt.Errorf("cannot inspect SQLite profile")
	}
	db, err := sql.Open("sqlite3", uri.String()+"?mode=ro&_query_only=1&_busy_timeout=1000")
	if err != nil {
		return 0, 0, 0, err
	}
	defer db.Close()
	if err = db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil {
		return
	}
	if schema < 1 || schema > currentVersion {
		return schema, 0, 0, fmt.Errorf("unsupported SQLite schema %d", schema)
	}
	err = db.QueryRow("SELECT COUNT(*) FROM jobs WHERE released_at_ms IS NULL").Scan(&jobs)
	if err == nil && schema >= 3 {
		err = db.QueryRow("SELECT COUNT(*)" + pendingLeases).Scan(&pending)
	}
	return
}

type Store struct {
	db, reader *sql.DB
	budget     *budgetStore
}

// Opening the writer applies journal_mode=WAL. Check an existing file in
// read-only mode first so a downgrade cannot even switch the journal mode.
func checkExisting(uri url.URL, experimental bool) error {
	info, err := os.Stat(uri.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular SQLite database")
	}
	check, err := sql.Open("sqlite3", uri.String()+"?mode=ro&_query_only=1&_busy_timeout=1000")
	if err != nil {
		return err
	}
	defer check.Close()
	var version int
	if err = check.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if experimental && version == experimentVersion {
		return nil
	}
	if experimental || version < 0 || version > currentVersion {
		return fmt.Errorf("unsupported SQLite schema %d", version)
	}
	return nil
}

func Open(dir string) (*Store, error) { return open(dir, nil) }

func OpenExperimental(dir string, c memorybudget.Config) (*Store, error) {
	if c.Node == "" || len(c.Node) > 128 || c.Read == nil || c.Limit < 0 || c.Reserve < 0 {
		return nil, fmt.Errorf("invalid RAM experiment")
	}
	// No server socket owns an experimental profile. Hold the directory
	// lock until Close so a second coordinator cannot recover live work.
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	s, err := open(dir, &c)
	if err != nil {
		lock.Close()
		return nil, err
	}
	s.budget.lock = lock
	return s, nil
}

func open(dir string, cfg *memorybudget.Config) (*Store, error) {
	uri := url.URL{Scheme: "file", Path: filepath.Join(dir, "broker.sqlite")}
	if err := checkExisting(uri, cfg != nil); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", uri.String()+"?_journal_mode=WAL&_foreign_keys=on&_synchronous=FULL&_busy_timeout=3000&_txlock=immediate&_cache_size=-1024")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if cfg != nil {
		err = initExperiment(db, *cfg)
	} else if err = backupBeforeUpgrade(db, dir); err == nil {
		err = migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	reader, err := sql.Open("sqlite3", uri.String()+"?mode=ro&_query_only=1&_busy_timeout=1000&_cache_size=-1024")
	if err != nil {
		db.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(1)
	reader.SetConnMaxIdleTime(time.Minute)
	s := &Store{db: db, reader: reader}
	if cfg != nil {
		s.budget = &budgetStore{Reader: memorybudget.NewReader(*cfg), now: time.Now}
	}
	return s, nil
}

func backupBeforeUpgrade(db *sql.DB, dir string) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 || version >= currentVersion {
		return nil
	}
	name := filepath.Join(dir, fmt.Sprintf("broker.v%d.%d.sqlite.bak", version, time.Now().UnixNano()))
	if _, err := db.Exec("VACUUM INTO ?", name); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	return os.Chmod(name, 0600)
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		if _, err = tx.Exec(schema); err != nil {
			return err
		}
		fallthrough
	case 1:
		if _, err = tx.Exec(queueSchema); err != nil {
			return err
		}
		fallthrough
	case 2:
		if _, err = tx.Exec(leaseSchema); err != nil {
			return err
		}
		fallthrough
	case 3:
		if _, err = tx.Exec(leaseEventsSchema); err != nil {
			return err
		}
		fallthrough
	case 4:
		if _, err = tx.Exec(groupMemorySchema); err != nil {
			return err
		}
		fallthrough
	case 5:
		if _, err = tx.Exec(resourceMemorySchema); err != nil {
			return err
		}
		fallthrough
	case 6:
		if _, err = tx.Exec(forecastSchema); err != nil {
			return err
		}
		fallthrough
	case 7:
		if _, err = tx.Exec(retentionSchema); err != nil {
			return err
		}
	case currentVersion:
	default:
		return fmt.Errorf("unsupported SQLite schema %d", version)
	}
	return tx.Commit()
}
func (s *Store) Close() error {
	if s.budget != nil {
		defer s.budget.lock.Close()
	}
	s.reader.Close()
	return s.db.Close()
}
