# Agent Guidelines

## Engineering Rules
- Keep all binaries pure Go with `CGO_ENABLED=0` and zero external dependencies unless clearly justified.
- Keep every non-test Go file at or below 1,000 lines, including comments and blank lines.
- Target Go `1.24` stdlib compatibility so local builds match `.github/workflows/ci.yml`.
- Never commit secrets, API keys, tokens, cookies, or browser profiles.
- Keep `fleet-plugin/manifest.json` valid against `bdatdo0601/fleet` `plugins.ValidateManifest`.

## Local Checks
- Run `make vet && make test` before every commit.
- Run `make build` when changing `cmd/`, `internal/`, or `Makefile`.
- Run `make package` when changing `fleet-plugin/`, `vm/`, `scripts/package-plugin-release.mjs`, or release layout.
- Run `shellcheck scripts/lima-setup.sh` when editing shell scripts.

## Security Invariants
- Never mount host home directories, Fleet vaults, `OP_SERVICE_ACCOUNT_TOKEN`, or the `op` CLI inside the Lima VM.
- Keep Tier 2 1Password resolution strictly in memory on the host plugin process, scoped to `FleetDesktop`.
- Never allow untrusted event triggers to enable `auto` mode, `commit_gate: auto`, or `fill_secret`.
- Keep the hard destructive floor (`delete_account`, `shell_pipe`) active even when per-site `auto` grants are enabled.
