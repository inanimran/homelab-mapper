# Development

Each component is its own Go module and requires **Go 1.26+**:

```bash
cd agent
go test ./...
go vet ./...

cd ../server
go test ./...
go vet ./...
```

Run them locally:

```bash
(cd server && DB_PATH=./data.db go run .)
(cd agent && AUTH_TOKEN=$(openssl rand -hex 16) CERT_DIR=./certs go run .)
```

The agent needs access to the Docker socket to list containers; without it, it
serves system metrics only.

The compose files use published images, so `docker compose up --build` will not
build from source. To build images locally:

```bash
docker build -t homelab-mapper-server ./server
docker build -t homelab-mapper-agent ./agent
```

Then point the `image:` fields in the compose files at those tags.

## Demo data

`scripts/seed_test_data.py` fills an existing database with demo hosts and
containers. It **deletes all hosts and containers**, so it requires `--force`
and is meant for development only. Start the server once so it creates the
database and applies migrations, then:

```bash
python3 scripts/seed_test_data.py --force            # server/data.db
python3 scripts/seed_test_data.py --force ./data.db  # explicit path
```

The seeded hosts point at unreachable documentation IPs (`192.0.2.x`), so the
poller marks them offline within ~15–30 seconds. The script is for UI work only.

## CI and releases

GitHub Actions (`.github/workflows/ci.yml`) runs on every push to `main`, every
pull request to `main`, and tags matching `v*`:

- `gofmt`, `go vet`, `go test -race`, and `govulncheck` for both modules.
- Multi-arch (`linux/amd64`, `linux/arm64`) image builds with Buildx.

Images are published to the GitHub Container Registry:

- `ghcr.io/inanimran/homelab-mapper-server`
- `ghcr.io/inanimran/homelab-mapper-agent`

Tags:

- A stable git tag `vX.Y.Z` publishes `X.Y.Z`, `X.Y`, and `latest`. Prereleases
  (e.g. `v1.0.0-rc.1`) do not get `latest`.
- Every push to `main` publishes `edge`.
- Every build also gets a `sha-<commit>` tag.

Pull requests build images without pushing them.
