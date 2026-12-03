# StudyHub — 3-Member Team Project (Go + SQLite + GLM-5.3-Flash)

A unified **Notes, Quiz, and Flashcards** web application built in **Go** with **SQLite** and security hardening.

## Team Scope & Feature Status
- **Shared Core (excluded from individual member feature counts):** User Management (`/api/auth/register`, `/api/auth/login`, `/api/auth/logout`, `/api/auth/me`, `/api/admin/users`, `/api/admin/users/{id}/role`) with `admin` / `member` roles.
- **Member 1 — Quiz (Implemented):**
  - Relational CRUD: `quizzes` → `quiz_questions` → `quiz_attempts` (`ON DELETE CASCADE`)
  - External API: **GLM-5.3-Flash** quiz generator (`POST /api/quizzes/generate`)
  - Secure API: authenticated endpoints, server-side answer grading, owner/admin RBAC
- **Member 2 — Notes (WIP):** `notes` table migrated; `/api/notes` returns `501 Not Implemented` + UI tab stub.
- **Member 3 — Flashcards (WIP):** `flashcard_decks` & `flashcards` tables migrated; `/api/flashcards` returns `501 Not Implemented` + UI tab stub.

## Security Hardening Applied
- `bcrypt` password hashing (`golang.org/x/crypto/bcrypt`)
- CSPRNG session tokens (`crypto/rand`) stored as SHA-256 hashes in SQLite
- `HttpOnly`, `SameSite=Lax` session cookies + constant-time `X-CSRF-Token` validation on cookie mutations (or `Authorization: Bearer <token>` for API clients)
- Role-based access control (`admin` vs `member`) & resource ownership checks (IDOR protection)
- Parameterized SQL queries (`modernc.org/sqlite`)
- Per-IP fixed-window rate limiting on auth, generator, and API routes
- `http.MaxBytesReader` (1 MB) + HTTP server timeouts
- Security headers (`X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy`, `Referrer-Policy`, `Permissions-Policy`)

## Quick Start

1. **Start the GLM-5.3-Flash local proxy (for AI quiz generation):**
   ```powershell
   uv run --python 3.12 --with "g4f[api,gui]" g4f api --port 1337
   ```
   *(Or set `GLM_API_URL` / `GLM_API_KEY` to any OpenAI-compatible GLM endpoint.)*

2. **Run StudyHub:**
   ```powershell
   cd studyhub
   go run ./cmd/server
   ```
   Open `http://localhost:8090`.

3. **Seeded Demo Accounts:**
   - Admin: `admin` / `Admin123!`
   - Member: `alice` / `Member123!`
