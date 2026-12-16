package database

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

// Initialize creates a SQLite database connection
func Initialize(dbPath string) (*sql.DB, error) {
	// Ensure directory exists
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}

	// WAL lets reads run while a write is in progress; busy_timeout waits for a lock
	// instead of failing with "database is locked".
	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on&_synchronous=NORMAL")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)

	if err := createTables(db); err != nil {
		return nil, err
	}

	return db, nil
}

func createTables(db *sql.DB) error {
	schema := `
	-- Settings table for global and year-specific settings
	CREATE TABLE IF NOT EXISTS settings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		key TEXT NOT NULL UNIQUE,
		value TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	-- Year configurations
	CREATE TABLE IF NOT EXISTS year_config (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		year INTEGER NOT NULL UNIQUE,
		vacation_days INTEGER DEFAULT 22,
		reserved_days INTEGER DEFAULT 0,
		optimization_strategy TEXT DEFAULT 'balanced',
		work_week TEXT DEFAULT '["monday","tuesday","wednesday","thursday","friday"]',
		optimizer_notes TEXT DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	-- Manual vacation days set by user
	CREATE TABLE IF NOT EXISTS vacation_days (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		year INTEGER NOT NULL,
		date TEXT NOT NULL,
		is_manual BOOLEAN DEFAULT TRUE,
		note TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(year, date)
	);

	-- Calculated optimal vacation days
	CREATE TABLE IF NOT EXISTS optimal_vacations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		year INTEGER NOT NULL,
		date TEXT NOT NULL,
		block_id INTEGER,
		consecutive_days INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(year, date)
	);

	-- Portuguese holidays (can vary by year for some)
	CREATE TABLE IF NOT EXISTS holidays (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		year INTEGER NOT NULL,
		date TEXT NOT NULL,
		name TEXT NOT NULL,
		type TEXT DEFAULT 'national',
		location TEXT DEFAULT '',
		UNIQUE(year, date, type, location)
	);

	-- Last downloaded company calendar (raw iCal), so it survives restarts and outages
	CREATE TABLE IF NOT EXISTS company_calendar (
		source TEXT PRIMARY KEY,
		body TEXT NOT NULL,
		fetched_at INTEGER NOT NULL
	);

	-- Chat history for AI interactions
	CREATE TABLE IF NOT EXISTS chat_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		year INTEGER NOT NULL,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	-- Insert default settings if not exist
	INSERT OR IGNORE INTO settings (key, value) VALUES 
		('openai_api_key', ''),
		('ai_provider', 'github'),
		('ai_model', 'openai/gpt-4o-mini'),
		('backend_port', '8080'),
		('frontend_port', '5173'),
		('default_work_week', '["monday","tuesday","wednesday","thursday","friday"]'),
		('default_vacation_days', '22'),
		('default_optimization_strategy', 'balanced'),
		('work_city', ''),
		('calendarific_api_key', ''),
		('ai_base_url', ''),
		('company_calendar_url', ''),
		('company_calendar_mode', 'replace');
	`

	_, err := db.Exec(schema)
	if err != nil {
		return err
	}

	// Migrations for databases created by older versions.
	columns := []struct{ table, column, def string }{
		{"year_config", "reserved_days", "INTEGER DEFAULT 0"},
		{"year_config", "optimizer_notes", "TEXT DEFAULT ''"},
		{"holidays", "location", "TEXT DEFAULT ''"},
	}
	for _, col := range columns {
		has, err := hasColumn(db, col.table, col.column)
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", col.table, col.column, col.def)); err != nil {
				return fmt.Errorf("migration %s.%s: %w", col.table, col.column, err)
			}
		}
	}

	// National holidays are computed now; only municipal ones are stored. Settings that
	// are no longer used are dropped.
	cleanup := []string{
		`DELETE FROM holidays WHERE type != 'municipal'`,
		`DELETE FROM settings WHERE key IN ('backend_port', 'frontend_port')`,
		`CREATE INDEX IF NOT EXISTS idx_chat_history_year ON chat_history(year, id)`,
		`CREATE INDEX IF NOT EXISTS idx_optimal_vacations_year ON optimal_vacations(year)`,
	}
	for _, q := range cleanup {
		if _, err := db.Exec(q); err != nil {
			return fmt.Errorf("migration %q: %w", q, err)
		}
	}
	return nil
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}
