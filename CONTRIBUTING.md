# Contributing

Thanks for your interest in codex-client.

## Development

The client is stdlib-only Go. You need a Go toolchain and a local `codex`
binary (the client drives `codex app-server`).

```sh
go vet ./...
go test -race ./...
go build -o mcodex ./cmd/mcodex
```

## Pull requests

- Keep changes focused; one topic per PR.
- Add or update tests for behavior changes. Offline tests use a fake
  app-server, so they do not need network access or credentials.
- Keep the CLI backward compatible unless the change is clearly worth a
  breaking release, and call it out in the PR description.
- Questions and ideas are welcome in
  [Discussions](https://github.com/miyune1314/codex-client/discussions).

## License

By contributing you agree that your contributions are licensed under the
project's license (see `LICENSE`).
