# Repository instructions

- Work on a focused branch, open a pull request and use English Conventional Commits. Keep docs, user-facing strings and review text in English.
- Keep each data source in its own package. Use Go, PostgreSQL and GORM. Keep the service small and use the standard library where practical.
- Keep ingest and MCP keys independent. Use GORM for all database operations. Do not use raw SQL APIs or literal SQL clauses outside parameterized `Where` predicates. Treat imported content as untrusted data. Never log credentials, message bodies, addresses or callback URLs.
- Use synthetic fixtures only. Never commit personal exports, real deployment settings, account identifiers, production credentials or private infrastructure configuration.
- Preserve atomic imports, stable IDs, incremental recovery and transactional event delivery. Historical data and retries must not trigger new events.
- Use Ginkgo, Gomega and gomock for tests. Run gofmt, go vet ./..., go test -race -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./... with an isolated TEST_DATABASE_URL, then ./scripts/check-coverage.sh coverage.out. Keep overall coverage above 90%.
- Test the Shortcut wire format with synthetic records. Keep all shared signing inputs free of credentials. Record device verification limits.
- Build Linux AMD64 and ARM64 images on native runners. Keep releases manual and publish the multi-architecture image to GHCR.
