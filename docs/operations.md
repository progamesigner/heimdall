# Run and maintain Heimdall

## Network and storage

[Build from source](../README.md#try-one-task) or use Docker. Export `HEIMDALL_DATABASE_URL` and `HEIMDALL_OWNER_TOKEN` before starting the container. Use a PostgreSQL address reachable from inside the container. In `heimdall.yaml`, set `public_addr` to `0.0.0.0:7841`, `owner_addr` to `0.0.0.0:7842` and `public_url` to your HTTPS origin. For an existing database, follow the [upgrade instructions](../README.md#upgrade-from-v031) first.

```sh
docker build -t heimdall .
docker run --rm --entrypoint /dbmate -e DATABASE_URL="$HEIMDALL_DATABASE_URL" heimdall \
  --migrations-dir /migrations --no-dump-schema --migration-lock migrate
docker run --name heimdall -e HEIMDALL_DATABASE_URL -e HEIMDALL_OWNER_TOKEN \
  -p 127.0.0.1:7841:7841 -p 127.0.0.1:7842:7842 \
  -v "$PWD/heimdall.yaml:/home/nonroot/heimdall.yaml:ro" heimdall
```

Run CLI commands inside this container with `docker exec heimdall /heimdall state`, replacing `state` as needed. The minimal image doesn't include local wake programs like `hc` or `msmtp`.

Forward HTTPS traffic to port 7841 only. Port 7842 serves the private owner API. Keep the container on a trusted network because both listeners bind to all interfaces inside the container.

For a temporary test with dummy data you can run `ssh -R 80:localhost:7841 nokey@localhost.run`. Use the assigned HTTPS origin as the public URL. The free domain can change within minutes, which breaks existing OAuth connections.

The server reads `heimdall.yaml` in the working directory unless `HEIMDALL_CONFIG_FILE` points elsewhere. Start with `version: 1`. Heimdall expands `${VAR}` in string values after parsing YAML. Unknown keys and unset variables stop startup.

| Setting | Purpose |
| --- | --- |
| `public_addr` / `owner_addr` | Native listeners default to `127.0.0.1:7841` and `127.0.0.1:7842`. |
| `public_url` | Exact public base URL for the OAuth issuer, without `/mcp`. If omitted, Heimdall uses the request host and assumes HTTPS outside localhost. |
| `database_url` | Use `${HEIMDALL_DATABASE_URL}` for a dedicated PostgreSQL database. |
| `HEIMDALL_OWNER_URL` | CLI destination, normally `http://127.0.0.1:7842`. |
| `owner_token` | Use `${HEIMDALL_OWNER_TOKEN}` so the CLI and server share the token. Give every replica the same random token and keep it private. |
| `log_level` | Defaults to `info`. Use `debug` to trace MCP methods and tool names during setup. |

## Kubernetes

- Multiple daemons can share one database. Another replica can take over unfinished notifications, so recipients may receive duplicates.
- Set `HEIMDALL_DATABASE_URL` and `HEIMDALL_OWNER_TOKEN` from a Secret. Mount the file at `/home/nonroot/heimdall.yaml` in each Pod.
- Run the same image as an init container with `/dbmate --migrations-dir /migrations --no-dump-schema --migration-lock migrate`. Set `DATABASE_URL` from the same Secret. If PostgreSQL runs without TLS, include `sslmode=disable` in the URL. The lock lets replicas migrate concurrently.
- Set `terminationGracePeriodSeconds` to at least 40. Heimdall allows 35 seconds for shutdown, including up to 30 seconds for an in-flight delivery.
- Probe `GET /healthz` on port 7841. It answers as long as the process serves HTTP.
- Route only port 7841 through an Ingress. Limit port 7842 to the Pods of the owner's tools with a NetworkPolicy.

## Back up and recover

Use PostgreSQL backups. Keep them private because they contain credentials and webhook secrets. Stop all replicas before restoring. A restore can undo revocations and bring back pending work, so review access and deliveries before restarting.

## Development

Each test creates and drops its own schema. Use a disposable PostgreSQL database.

```sh
createdb heimdall_test
export HEIMDALL_TEST_POSTGRES_URL=postgres:///heimdall_test
go test -race ./...
```

Add SQL files with `-- migrate:up` and `-- migrate:down` to [migrations](../migrations). To regenerate Jet tables, use a disposable database named `heimdall` and commit the changes under `internal/db`.

```sh
export DATABASE_URL=postgres:///heimdall
go tool dbmate --migrations-dir migrations --no-dump-schema --migration-lock migrate
go generate ./internal/store
```

The tool names from before the nine-tool core, such as `task_get` and `task_update`, have no aliases. Clients that used them get `unknown tool` and must refresh their tools. The Huginn and Muninn bridge is gone too, and its `HEIMDALL_BRIDGE`, `HEIMDALL_HUGINN_TOKEN`, `HEIMDALL_DISPATCH_TOKEN` and `HEIMDALL_MUNINN_TOKEN` settings are ignored.
