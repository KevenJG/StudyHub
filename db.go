package main

import (
	"database/sql"
	"log"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

var db *sql.DB

func connectDB(path string) {
	var err error
	db, err = sql.Open("sqlite", path)
	if err != nil {
		log.Fatal("Database open failed: ", err)
	}
	db.SetMaxOpenConns(1)

	if _, err = db.Exec(`PRAGMA foreign_keys = ON; PRAGMA journal_mode = WAL; PRAGMA busy_timeout = 5000;`); err != nil {
		log.Fatal("Database pragma failed: ", err)
	}
	if err = createTables(); err != nil {
		log.Fatal("Database migration failed: ", err)
	}
	if err = seedDefaults(); err != nil {
		log.Fatal("Database seed failed: ", err)
	}
}

func createTables() error {
	schema := `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL UNIQUE,
	email TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member')),
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS quizzes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	title TEXT NOT NULL,
	topic TEXT NOT NULL,
	difficulty TEXT NOT NULL DEFAULT 'medium',
	source TEXT NOT NULL DEFAULT 'manual',
	is_public INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS quiz_questions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	quiz_id INTEGER NOT NULL,
	prompt TEXT NOT NULL,
	options_json TEXT NOT NULL,
	correct_index INTEGER NOT NULL,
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

CREATE TABLE IF NOT EXISTS notes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	title TEXT NOT NULL,
	content TEXT NOT NULL,
	source_type TEXT NOT NULL DEFAULT 'manual',
	source_filename TEXT NOT NULL DEFAULT '',
	is_public INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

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
);`
	_, err := db.Exec(schema)
	return err
}

func seedDefaults() error {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	adminHash, _ := bcrypt.GenerateFromPassword([]byte("Admin123!"), bcrypt.DefaultCost)
	memberHash, _ := bcrypt.GenerateFromPassword([]byte("Member123!"), bcrypt.DefaultCost)

	res, err := db.Exec(
		`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, ?)`,
		"admin", "admin@studyhub.local", string(adminHash), "admin",
	)
	if err != nil {
		return err
	}
	adminID, _ := res.LastInsertId()

	_, err = db.Exec(
		`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, ?)`,
		"alice", "alice@studyhub.local", string(memberHash), "member",
	)
	if err != nil {
		return err
	}

	qRes, err := db.Exec(
		`INSERT INTO quizzes (user_id, title, topic, difficulty, source, is_public) VALUES (?, ?, ?, ?, ?, ?)`,
		adminID, "Web Security Basics", "OWASP & HTTP Hardening", "easy", "manual", 1,
	)
	if err != nil {
		return err
	}
	quizID, _ := qRes.LastInsertId()

	samples := []struct {
		prompt, options, explanation string
		correct, pos                 int
	}{
		{"Which cookie attribute prevents JavaScript from reading the session token?", `["HttpOnly","SameSite=None","Domain","Max-Age"]`, "HttpOnly blocks document.cookie access.", 0, 0},
		{"What is the primary defense against SQL Injection?", `["Base64 encoding","Parameterized queries","Disabling HTTPS","Hiding errors"]`, "Parameterized queries separate SQL code from user data.", 1, 1},
		{"Which HTTP header prevents MIME-type sniffing?", `["X-Content-Type-Options: nosniff","Cache-Control: public","Accept-Encoding: gzip","X-Powered-By: Go"]`, "nosniff forces browsers to honor Content-Type.", 0, 2},
	}
	for _, s := range samples {
		_, _ = db.Exec(
			`INSERT INTO quiz_questions (quiz_id, prompt, options_json, correct_index, explanation, position) VALUES (?, ?, ?, ?, ?, ?)`,
			quizID, s.prompt, s.options, s.correct, s.explanation, s.pos,
		)
	}
	return nil
}
