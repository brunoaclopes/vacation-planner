# Portuguese Vacation Planner

A monorepo application to optimize your vacation days around Portuguese holidays.

## Structure

- `backend/` - Go API server with SQLite database
- `frontend/` - React TypeScript app with Material UI

## Features

- 📅 Year calendar view with Portuguese holidays
- 🧮 Vacation optimization algorithms
- 💬 AI-powered chat to interact with calendar
- ⚙️ Configurable settings (work week, ports, API keys)
- 📊 Multiple year support with independent configurations
- 🌍 Internationalization (English and Portuguese)

## Quick Start with Docker

### Using Pre-built Image (Recommended)

```bash
docker run -d \
  --name vacation-planner \
  -p 8080:80 \
  -v vacation-planner-data:/app/data \
  ghcr.io/brunoaclopes/vacation-planner:latest
```

The app will be available at http://localhost:8080

### TrueNAS SCALE Deployment

1. Go to **Apps** → **Discover Apps** → **Custom App**
2. Configure:
   - **Image**: `ghcr.io/brunoaclopes/vacation-planner:latest`
   - **Port**: Map container port `80` to your desired host port (e.g., `8080`)
   - **Storage**: Mount a host path or volume to `/app/data` for persistence
3. Deploy and access at `http://TRUENAS_IP:8080`

### Using Docker Compose

```bash
# Clone the repo
git clone https://github.com/brunoaclopes/vacation-planner.git
cd vacation-planner

# Build and start containers
docker compose up -d

# View logs
docker compose logs -f

# Stop containers
docker compose down
```

## Development Setup

### Using Make

```bash
# Install dependencies and start dev servers
make all

# Or separately:
make install  # Install dependencies
make dev      # Start both servers
```

### Manual Setup

#### Backend

```bash
cd backend
go mod download
go run cmd/server/main.go
```

#### Frontend

```bash
cd frontend
npm install
npm run dev
```

## Docker Commands

```bash
make docker-build   # Build Docker images
make docker-up      # Start containers
make docker-down    # Stop containers
make docker-logs    # View logs
make docker-clean   # Remove containers, images, and volumes
```

## Configuration

Default ports:
- Backend: 8080
- Frontend: 5173 (dev) / 80 (Docker)

Data is stored in SQLite at `/app/data/calendar.db`.

### Environment variables

| Variable | Default | Purpose |
|----------|---------|---------|
| `AUTH_TOKEN` | *(empty)* | When set, the API requires this token. The web app asks for it once and remembers it in the browser. Recommended when the app is reachable by others. |
| `CORS_ORIGINS` | *(empty)* | Comma-separated origins allowed to call the API from another site. Empty means same origin only. |
| `DB_PATH` | `./data/calendar.db` | SQLite database file. |
| `PORT` | `8080` | Backend port. |

API keys are stored in the database and are never sent back to the browser.

### AI assistant

Settings → AI Integration supports three providers:

- **GitHub Models**: a GitHub token with the `models` permission.
- **OpenAI**: an OpenAI API key.
- **OpenAI-compatible server**: any server with `GET /v1/models` and `POST /v1/chat/completions`
  (Ollama `http://<host>:11434/v1`, LM Studio, vLLM, llama.cpp, LiteLLM, a home proxy...).
  Enter the address and, if the server needs one, a key; save, then pick a model.

AI calls may take up to 5 minutes, so slow self-hosted models work.

### Holidays

The 13 national holidays are computed (Easter-based ones included), so every year works offline.
Municipal holidays need a free [Calendarific](https://calendarific.com) key and a work city; they
are cached in the database.

### Optimizer

Every strategy spends the whole vacation budget (total − reserved − manual days). It looks at
every possible break, counts the weekends and holidays next to it, and picks the best
combination: *bridge holidays* maximises days off per vacation day, *longest blocks* prefers a
few long breaks, *balanced* sits in between, and *smart* lets the AI choose among the best
breaks following your notes. In the current year, only future days are planned.

## Docker Images

| Image | Description |
|-------|-------------|
| `ghcr.io/brunoaclopes/vacation-planner:latest` | All-in-one (recommended) |
| `ghcr.io/brunoaclopes/vacation-planner-backend:latest` | Backend only |
| `ghcr.io/brunoaclopes/vacation-planner-frontend:latest` | Frontend only |

## License

MIT
