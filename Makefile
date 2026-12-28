build:
	CGO_ENABLED=0 go build -o bin/github-res ./cmd/github-res
test:
	CGO_ENABLED=0 go test ./...
