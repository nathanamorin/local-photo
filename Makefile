.PHONY: up down logs dev test test-db test-db-stop build cli docker fmt

TEST_DB_URL ?= postgres://postgres:postgres@localhost:5434/local_photo_test?sslmode=disable

# Full dev stack (server with hot reload + PostgreSQL + SeaweedFS S3) in Docker.
# Web UI: http://localhost:8080   CLI/API: http://localhost:8081   metrics: :9090
up:
	docker compose up --build -d
	$(MAKE) logs

down:
	docker compose down

logs:
	docker compose logs -f server

# Start a throwaway PostgreSQL for `make test`.
test-db:
	docker run -d --rm --name local-photo-test-pg -e POSTGRES_PASSWORD=postgres \
		-e POSTGRES_DB=local_photo_test -p 5434:5432 postgres:16-alpine
	until docker exec local-photo-test-pg pg_isready -U postgres >/dev/null 2>&1; do sleep 1; done

test-db-stop:
	docker rm -f local-photo-test-pg

# gofmt, vet, and every test (database tests need `make test-db`).
test:
	gofmt -l . | (! grep .)
	go vet ./...
	LOCAL_PHOTO_TEST_DATABASE_URL="$(TEST_DB_URL)" go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o local-photo-server ./cmd/server

# Build and install the CLI into $GOPATH/bin.
cli:
	CGO_ENABLED=0 go install -trimpath -ldflags="-s -w" ./cmd/local-photo

docker:
	docker build -t local-photo .

fmt:
	gofmt -w .
