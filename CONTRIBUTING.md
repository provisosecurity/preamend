# Contributing

The most useful thing you can send is **Terraform that preamend reads wrong**.
Open an issue with the smallest `.tf` snippet that shows it, with your own names
taken out.

For anything bigger than a small fix, open an issue first so we can agree on
the approach.

## Good places to start

- Read versions from a map used with `for_each`
- Log in to private OCI registries
- Open merge requests on GitLab

## Working on the code

You need Go 1.27 or newer.

```bash
go test ./...
go vet ./...
go run ./cmd/preamend --dir examples/shop
```

| Folder | What's in it |
|---|---|
| `cmd/preamend` | Options, output, git and pull requests |
| `internal/upgrade` | Reading Terraform, fetching charts, the report |
| `internal/versions` | Comparing versions |

Please add a test with each change. Tests use a local server, so they need no
network.

Contributions are licensed under the [Apache License 2.0](LICENSE).
