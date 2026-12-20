package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func sqliteURI(path, query string) string {
	u := url.URL{Scheme: "file", Path: path, RawQuery: query}
	return u.String()
}

// copySQLite copies a database that may be in use, with SQLite's backup API:
// the copy is the database as of one moment, with everything that is still in
// the write-ahead log. It copies all pages in one step, because SQLite starts
// over when another program writes between two steps. In WAL mode nobody waits
// for it; with a rollback journal, writers wait until it is done.
func copySQLite(src, dst string) error {
	err := backupSQLite(src, dst, "ro")
	if err != nil { // a journal left by a crash has to be rolled back first, which needs write access
		if e := backupSQLite(src, dst, "rw"); e == nil {
			return nil
		}
	}
	return err
}

func backupSQLite(src, dst, mode string) error {
	db, err := sql.Open("sqlite", sqliteURI(src, "mode="+mode+"&_pragma=busy_timeout(30000)"))
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(c any) error {
		b, err := c.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(sqliteURI(dst, ""))
		if err != nil {
			return err
		}
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
			var se *sqlite.Error
			_, err = b.Step(-1)
			busy := errors.As(err, &se) && (se.Code()&0xff == sqlite3.SQLITE_BUSY || se.Code()&0xff == sqlite3.SQLITE_LOCKED)
			if !busy || time.Now().After(deadline) {
				break
			}
		}
		return errors.Join(err, b.Finish())
	})
}

// checkSQLite looks for damage in a database nobody has open. quick leaves out
// comparing indexes with their tables.
func checkSQLite(path string, quick bool) error {
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro&immutable=1"))
	if err != nil {
		return err
	}
	defer db.Close()
	pragma := "PRAGMA integrity_check(1)"
	if quick {
		pragma = "PRAGMA quick_check(1)"
	}
	var res string
	if err := db.QueryRow(pragma).Scan(&res); err != nil {
		// the app's own collations, functions and modules are unknown here
		for _, s := range []string{"no such collation", "no such module", "no such function", "unknown function", "unknown tokenizer", "no such tokenizer"} {
			if strings.Contains(err.Error(), s) {
				return nil
			}
		}
		return err
	}
	if res != "ok" {
		return fmt.Errorf("the database is damaged: %s", strings.Join(strings.Fields(res), " "))
	}
	return nil
}
