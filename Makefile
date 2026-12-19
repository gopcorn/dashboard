.PHONY: build test vet run db

build:
	go build -o bin/dashboard ./cmd/dashboard

vet:
	go vet ./...

# The tests that use PostgreSQL are skipped unless DASHBOARD_TEST_DATABASE_URL is set.
# "make db" starts a database for them.
test:
	go test -race -count=1 ./...

db:
	docker run -d --name dashboard-pg -e POSTGRES_PASSWORD=dash -e POSTGRES_DB=dashboard -p 55432:5432 postgres:17
	@echo 'export DASHBOARD_TEST_DATABASE_URL=postgres://postgres:dash@localhost:55432/dashboard'

run: build
	DASHBOARD_DEV=true ./bin/dashboard
