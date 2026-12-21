package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"syscall"

	"github.com/golang-migrate/migrate/v4"
	migratesqlite "github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

var ErrStateLocked = errors.New("another controller already holds the state directory lock")

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	*Queries
	conn *sql.DB
	lock *os.File
}

func Open(ctx context.Context, path string) (_ *Store, returnErr error) {
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(path), "controller.lock"),
		os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, lock.Close())
		}
	}()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrStateLocked
		}
		return nil, err
	}
	store, err := open(ctx, path)
	if err != nil {
		return nil, err
	}
	store.lock = lock
	return store, nil
}

// OpenSibling uses the same controller lock. Close siblings before closing the original store.
func (s *Store) OpenSibling(ctx context.Context, path string) (*Store, error) {
	if s.lock == nil || filepath.Dir(path) != filepath.Dir(s.lock.Name()) {
		return nil, os.ErrInvalid
	}
	return open(ctx, path)
}

// RetrieveTaskSession reads live controller state without taking its lock or running migrations.
func RetrieveTaskSession(ctx context.Context, path, id string) (_ GetTaskSessionRow, returnErr error) {
	dsn := url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "mode=ro&_pragma=busy_timeout(5000)",
	}
	conn, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return GetTaskSessionRow{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, conn.Close()) }()
	return New(conn).GetTaskSession(ctx, id)
}

func open(ctx context.Context, path string) (_ *Store, returnErr error) {
	dsn := url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)",
	}
	conn, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, conn.Close())
		}
	}()
	conn.SetMaxOpenConns(1)
	if err := conn.PingContext(ctx); err != nil {
		return nil, err
	}
	if err := migrateSchema(conn); err != nil {
		return nil, err
	}
	return &Store{
		Queries: New(conn),
		conn:    conn,
	}, nil
}

func (s *Store) Close() error {
	err := s.conn.Close()
	if s.lock != nil {
		err = errors.Join(err, s.lock.Close())
	}
	return err
}

func (s *Store) Transaction(ctx context.Context, apply func(*Queries) error) (returnErr error) {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	if err := apply(s.Queries.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateSchema(conn *sql.DB) (returnErr error) {
	source, err := iofs.New(migrations, "migrations")
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, source.Close()) }()
	driver, err := migratesqlite.WithInstance(conn, &migratesqlite.Config{})
	if err != nil {
		return err
	}
	upgrade, err := migrate.NewWithInstance("iofs", source, "sqlite", driver)
	if err != nil {
		return err
	}
	if err := upgrade.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}
