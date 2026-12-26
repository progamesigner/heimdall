# Run and maintain Heimdall

## Network and storage

[Build from source](../README.md#try-one-task) or use Docker. The Go 1.27.5 build works with `CGO_ENABLED=0` because the SQLite driver is pure Go.

```sh
docker build -t heimdall .
docker run --name heimdall -v heimdall:/data \
  -p 127.0.0.1:7841:7841 -p 127.0.0.1:7842:7842 \
  -e HEIMDALL_PUBLIC_URL=https://heimdall.example.com heimdall
```

Run CLI commands inside this container with `docker exec heimdall /heimdall state`, replacing `state` as needed. The minimal image doesn't include local wake programs like `hc` or `msmtp`.

Forward HTTPS traffic to port 7841 only. Port 7842 serves the private owner API. Keep the container on a trusted network because both listeners bind to all interfaces inside the container.

For a temporary test with dummy data you can run `ssh -R 80:localhost:7841 nokey@localhost.run`. Use the assigned HTTPS origin as the public URL. The free domain can change within minutes, which breaks existing OAuth connections.

| Setting | Purpose |
| --- | --- |
| `-public` / `-owner` | Native listeners default to `127.0.0.1:7841` and `127.0.0.1:7842`. |
| `-public-url` / `HEIMDALL_PUBLIC_URL` | Exact public base URL for the OAuth issuer, without `/mcp`. If omitted, Heimdall uses the request host and assumes HTTPS outside localhost. |
| `HEIMDALL_DATA` | State directory. Defaults to `~/.local/state/heimdall` on the host and `/data` in Docker. |
| `HEIMDALL_OWNER_URL` | CLI destination, normally `http://127.0.0.1:7842`. |
| `HEIMDALL_OWNER_TOKEN` | Overrides the `owner-token` file in the state directory for the daemon and CLI. `./heimdall owner-token` prints the effective secret. Keep it private. |
| `HEIMDALL_LOG_LEVEL` | Defaults to `info`. Use `debug` to trace MCP methods and tool names during setup. |
| `HEIMDALL_BRIDGE` | Path to the private [capability configuration](capabilities.md). Mount it read-only in Docker. Restart after edits. |
| `HEIMDALL_HUGINN_TOKEN` | Service key for [requests to Huginn](huginn.md). |
| `HEIMDALL_DISPATCH_TOKEN` | Separate key for Huginn to dispatch jobs over the private MCP endpoint. |
| `HEIMDALL_MUNINN_TOKEN` | Service credential for [shared notes](memory.md) if Muninn requires one. |

## Back up and recover

Heimdall keeps an append-only event log and supporting tables in SQLite. You can back up a running or stopped daemon. Use the same state directory as the daemon and choose a destination that doesn't exist.

```sh
./heimdall backup /safe/path/heimdall.db
```

The CLI runs `VACUUM INTO` against `heimdall.db` directly. The snapshot includes committed WAL data and all side tables without relying on the owner API. Keep it private. Even with mode `0600` it contains resident credentials, OAuth token hashes and webhook secrets. Save the separate `owner-token` file securely if you need to retain the same owner credential.

The snapshot also includes OAuth tool selections, pending decisions and approval previews. Keep the bridge file and service credentials separately. Restoring a snapshot can roll back revocations and approval use. Review access and reconcile outstanding work before exposing a restored instance.

To recover, stop the daemon and every other writer, then back up the current database to a different path. **Restore replaces the live database.**

```sh
./heimdall restore /safe/path/heimdall.db
```

Restore takes the same data directory lock as the daemon. It validates and migrates a temporary copy, replaces the database and clears stale WAL files. If the daemon or another restore holds the lock, the command stops. Restart Heimdall and check `./heimdall state`.

## Development

```sh
go test -race ./...
```

To run the Muninn integration test, set `HEIMDALL_TEST_MUNINN_BIN` to an absolute path to a local Muninn executable before testing. The test starts an isolated server with a temporary vault and exercises all six memory tools.

Take a backup before deploying a schema change. Add the next numbered SQL file under [migrations](../internal/store/migrations/) and append its filename to `migrations` in [store.go](../internal/store/store.go). Leave applied migrations intact. Each migration and its version record share one transaction. Use simple semicolon-separated statements. Avoid transaction control, triggers and semicolons inside strings.

Keep `0001_baseline.sql` as the compatibility fixture. `TestMigrationsPreserveBaselineState` builds the baseline with historical events, applies every migration and checks the reconstructed hub state, authentication and ID counters. Add tests for each data transformation.
