# CI/Build Path Filters — Mandatory

## ALL CI workflows and build triggers MUST use explicit path filters

**Every workflow that builds binaries, runs tests, or increments versions MUST only trigger on build-relevant file changes.**

### Required: Use `paths:` (allowlist), NOT `paths-ignore:` (blocklist)

`paths-ignore` is too loose — any new file type triggers builds. Always use explicit `paths:`.

### Build-relevant file patterns

```yaml
paths:
  - '**/*.go'
  - 'go.mod'
  - 'go.sum'
  - 'build.sh'
  - 'package.json'
  - '.github/workflows/<this-workflow>.yml'
```

### Rules

1. **Binary builds** only trigger on Go source, go.mod, go.sum, build.sh
2. **Docker image builds** only trigger on the same patterns plus Dockerfile
3. **Version increment hooks** must gate on the same build-relevant patterns
4. **Test workflows** must use the same path filters as build workflows
5. **NEVER use broad directory globs** like `internal/**` or `cmd/**` — these match markdown, JSON, backups, and other non-build files
6. **NEVER use `paths-ignore`** — it's a blocklist that triggers on any unlisted file type

### Why

- Unnecessary builds waste CI minutes and money
- Broad filters trigger builds on docs, config, and backup file changes
- Version increments on non-code changes create noise commits
