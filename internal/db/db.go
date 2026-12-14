package db

import (
	"database/sql"
	"fmt"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

// Open initializes the SQLite database with foreign keys, WAL mode, and schema migrations.
func Open(path string) (*sql.DB, error) {
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite handles concurrent readers well in WAL mode with a single writer pool.
	conn.SetMaxOpenConns(1)

	if _, err := conn.Exec(`PRAGMA foreign_keys = ON; PRAGMA journal_mode = WAL; PRAGMA busy_timeout = 5000;`); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("configure pragmas: %w", err)
	}

	if err := migrate(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}

	if err := seedDefaults(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("seed defaults: %w", err)
	}

	return conn, nil
}

func migrate(conn *sql.DB) error {
	schema := `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL UNIQUE,
	email TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member')),
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS sessions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	csrf_token TEXT NOT NULL,
	expires_at DATETIME NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS quizzes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	title TEXT NOT NULL,
	topic TEXT NOT NULL,
	difficulty TEXT NOT NULL DEFAULT 'medium' CHECK (difficulty IN ('easy', 'medium', 'hard')),
	source TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'glm_ai')),
	is_public INTEGER NOT NULL DEFAULT 0 CHECK (is_public IN (0, 1)),
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS quiz_questions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	quiz_id INTEGER NOT NULL,
	prompt TEXT NOT NULL,
	options_json TEXT NOT NULL,
	correct_index INTEGER NOT NULL CHECK (correct_index >= 0 AND correct_index <= 3),
	explanation TEXT NOT NULL DEFAULT '',
	position INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY (quiz_id) REFERENCES quizzes(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS quiz_attempts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	quiz_id INTEGER NOT NULL,
	user_id INTEGER NOT NULL,
	score INTEGER NOT NULL,
	total INTEGER NOT NULL,
	answers_json TEXT NOT NULL,
	completed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (quiz_id) REFERENCES quizzes(id) ON DELETE CASCADE,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Member 2: Notes relational table
CREATE TABLE IF NOT EXISTS notes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	title TEXT NOT NULL,
	content TEXT NOT NULL,
	source_filename TEXT NOT NULL DEFAULT '',
	source_type TEXT NOT NULL DEFAULT 'manual' CHECK (source_type IN ('manual', 'file_ai', 'ai_edited')),
	extracted_text TEXT NOT NULL DEFAULT '',
	is_public INTEGER NOT NULL DEFAULT 0 CHECK (is_public IN (0, 1)),
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Member 3 (WIP): Flashcards relational tables
CREATE TABLE IF NOT EXISTS flashcard_decks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	title TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS flashcards (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	deck_id INTEGER NOT NULL,
	front TEXT NOT NULL,
	back TEXT NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (deck_id) REFERENCES flashcard_decks(id) ON DELETE CASCADE
);
`
	if _, err := conn.Exec(schema); err != nil {
		return err
	}

	// Safe incremental migrations for pre-existing databases.
	noteColumns := []struct {
		name string
		ddl  string
	}{
		{"source_filename", `ALTER TABLE notes ADD COLUMN source_filename TEXT NOT NULL DEFAULT ''`},
		{"source_type", `ALTER TABLE notes ADD COLUMN source_type TEXT NOT NULL DEFAULT 'manual'`},
		{"extracted_text", `ALTER TABLE notes ADD COLUMN extracted_text TEXT NOT NULL DEFAULT ''`},
		{"is_public", `ALTER TABLE notes ADD COLUMN is_public INTEGER NOT NULL DEFAULT 0`},
	}
	for _, col := range noteColumns {
		exists, err := columnExists(conn, "notes", col.name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := conn.Exec(col.ddl); err != nil {
				return fmt.Errorf("add notes.%s: %w", col.name, err)
			}
		}
	}
	return nil
}

func columnExists(conn *sql.DB, table, col string) (bool, error) {
	rows, err := conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

func seedDefaults(conn *sql.DB) error {
	var count int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	adminHash, err := bcrypt.GenerateFromPassword([]byte("Admin123!"), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	memberHash, err := bcrypt.GenerateFromPassword([]byte("Member123!"), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, ?)`,
		"admin", "admin@studyhub.local", string(adminHash), "admin",
	)
	if err != nil {
		return err
	}
	adminID, _ := res.LastInsertId()

	if _, err := tx.Exec(
		`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, ?)`,
		"alice", "alice@studyhub.local", string(memberHash), "member",
	); err != nil {
		return err
	}

	// Seed one public sample quiz so the app is immediately testable.
	qRes, err := tx.Exec(
		`INSERT INTO quizzes (user_id, title, topic, difficulty, source, is_public) VALUES (?, ?, ?, ?, ?, ?)`,
		adminID, "Web Security Basics", "OWASP & HTTP Hardening", "easy", "manual", 1,
	)
	if err != nil {
		return err
	}
	quizID, _ := qRes.LastInsertId()

	sampleQuestions := []struct {
		prompt      string
		options     string
		correct     int
		explanation string
		pos         int
	}{
		{
			prompt:      "Which HTTP cookie attribute prevents client-side JavaScript from reading the session token?",
			options:     `["HttpOnly","SameSite=None","Domain","Max-Age"]`,
			correct:     0,
			explanation: "HttpOnly blocks document.cookie access, mitigating session theft via XSS.",
			pos:         0,
		},
		{
			prompt:      "What is the primary defense against SQL Injection in relational database queries?",
			options:     `["Base64 encoding inputs","Parameterized queries / prepared statements","Disabling HTTPS","Hiding database error messages only"]`,
			correct:     1,
			explanation: "Parameterized queries separate SQL code from user-supplied data.",
			pos:         1,
		},
		{
			prompt:      "Which HTTP header mitigates MIME-type sniffing attacks?",
			options:     `["X-Content-Type-Options: nosniff","Cache-Control: public","Accept-Encoding: gzip","X-Powered-By: Go"]`,
			correct:     0,
			explanation: "X-Content-Type-Options: nosniff instructs browsers to strictly honor Content-Type.",
			pos:         2,
		},
	}

	for _, sq := range sampleQuestions {
		if _, err := tx.Exec(
			`INSERT INTO quiz_questions (quiz_id, prompt, options_json, correct_index, explanation, position) VALUES (?, ?, ?, ?, ?, ?)`,
			quizID, sq.prompt, sq.options, sq.correct, sq.explanation, sq.pos,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}
