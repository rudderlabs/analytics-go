GO=go
GOLANGCI=github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.9.0
COVERAGE_MIN ?= 80

.PHONY: lint
lint: ## Run linters on all go files
	$(GO) run $(GOLANGCI) run -v

.PHONY: test
test: ## Run tests
	$(GO) test ./...

.PHONY: check-coverage
check-coverage: ## Verify coverage.out total meets COVERAGE_MIN
	@awk -v m="$(COVERAGE_MIN)" 'BEGIN { if (m !~ /^[0-9]+(\.[0-9]+)?$$/ || m + 0 < 0 || m + 0 > 100) { printf "Invalid COVERAGE_MIN: %s (expected a number between 0 and 100)\n", m > "/dev/stderr"; exit 1 } }'
	@$(GO) tool cover -func=coverage.out > coverage-func.txt
	@total="$$(tail -n 1 coverage-func.txt)"; \
	echo "$$total"; \
	pct="$$(printf '%s\n' "$$total" | awk '{gsub(/%/, "", $$NF); print $$NF}')"; \
	awk -v p="$$pct" -v m="$(COVERAGE_MIN)" 'BEGIN { if (p + 0 < m + 0) { printf "Coverage %.1f%% is below minimum %s%%\n", p, m > "/dev/stderr"; exit 1 } }'
