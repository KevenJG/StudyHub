# StudyHub

Web application for quizzes, notes (WIP), and flashcards (WIP), built with Go and SQLite.

## Prerequisites

- Git
- Go 1.27.4 or newer
- `uv` (optional, only if you want to run the local `g4f` `GLM-5.3-Flash` proxy)

## Install `uv` (optional)

Windows (PowerShell):

```powershell
winget install --id=astral-sh.uv -e
```

If you already have Python and `pip`:

```powershell
pip install uv
```

macOS / Linux:

```bash
curl -LsSf https://astral.sh/uv/install.sh | sh
```

Open a new terminal after installing so `uv` is on your `PATH`.

## Setup and run

1. Clone the repository:

```bash
git clone https://github.com/KevenJG/StudyHub.git
cd StudyHub
go mod download
```

2. (Optional) Start the local `g4f` proxy in a separate terminal for `GLM-5.3-Flash`:

```bash
uv run --python 3.12 --with "g4f[api,gui]" g4f api --port 1337
```

If you skip this step, quiz generation falls back to keyless Kilo Gateway / OVH routes, or you can set `GLM_API_KEY` for your own endpoint.

3. Start StudyHub:

```bash
go run ./cmd/server
```

Open `http://localhost:8090` in your browser. SQLite creates `studyhub.db` automatically on first run.

## Demo accounts

- Admin: `admin` / `Admin123!`
- Member: `alice` / `Member123!`

## Environment variables
(models use g4f)
| Variable | Default |
|---|---|
| `PORT` | `8090` |
| `DB_PATH` | `studyhub.db` |
| `GLM_API_URL` | `http://localhost:1337/v1/chat/completions` |
| `GLM_API_KEY` | empty |
| `GLM_MODEL` | `GLM-5.3-Flash` |
| `GLM_PROVIDER` | `GLM` |
| `COOKIE_SECURE` | `false` |
