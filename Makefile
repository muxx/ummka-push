.PHONY: check lint bundle integration

check: lint pre-stop integration image
	bash scripts/check-release.sh

.PHONY: pre-stop
pre-stop:
	@set -eu; dir=$$(mktemp -d); trap 'rm -r "$$dir"' EXIT; \
	go build -o "$$dir/sleep" ./service/sleep; \
	status=0; "$$dir/sleep" invalid || status=$$?; test "$$status" = 2; \
	start=$$(date +%s); "$$dir/sleep" 2; test "$$(date +%s)" -ge "$$((start + 2))"

lint:
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
	go mod tidy -diff
	go mod verify
	go vet ./...
	go test -race ./...
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.12.1 run ./...
	go run golang.org/x/vuln/cmd/govulncheck@v1.3.0 ./...

bundle:
	mkdir -p build/server
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o build/server/linux-amd64 ./plugin
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o build/server/linux-arm64 ./plugin
	COPYFILE_DISABLE=1 tar $(BUNDLE_FLAGS) -czf build/plugin.tar.gz -C plugin plugin.json -C "$(CURDIR)/build" server/linux-amd64 server/linux-arm64

integration: bundle
	CGO_ENABLED=0 GOOS=linux go test -trimpath -c -o build/check ./integration
	@set -eu; export DB_PASSWORD=$$(openssl rand -hex 16); \
	compose="docker compose -p ummka-push-$$$$ -f integration/compose.yaml"; \
	for image in \
	  mattermost/mattermost-team-edition:10.10.3@sha256:44fd363224e6954d8b8d5401d6c20114a6be5f71f87c446f545916b20d13ae79 \
	  mattermost/mattermost-enterprise-edition:12.1.0@sha256:059c6ae272a7d54c1f38ed946fb6005aca7b02a096192800da8ee0bd79ade0e7; do \
	  export MM_IMAGE=$$image; echo "$$image"; \
	  trap '$$compose down -v' EXIT; \
	  $$compose run --rm receiver; \
	  $$compose down -v; trap - EXIT; \
	done

.PHONY: image
image:
	@set -eu; dir=$$(mktemp -d); trap 'rm -r "$$dir"' EXIT; \
	for arch in amd64 arm64; do \
		docker buildx build --platform "linux/$$arch" --output "type=local,dest=$$dir/$$arch" .; \
		go version -m "$$dir/$$arch/usr/bin/sleep" | grep -F "GOARCH=$$arch"; \
		go version -m "$$dir/$$arch/push" | grep -F "GOARCH=$$arch"; \
	done
