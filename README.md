# overstock-api

Overstock API: business rules, data, ERP sync and live updates.

Written in Go. The OpenAPI contract in [`docs/openapi.yaml`](docs/openapi.yaml) is its single source.

Part of Overstock, with `overstock-api`, `overstock-web` and `overstock-app`. Changes reach `main` through pull requests.

## Run locally

You need Go; the version in `go.mod` is downloaded if yours is older. Docker is not needed.

1. Copy `.env.example` to `.env`.
2. In one terminal, start PostgreSQL 18 on port 54329. The first run downloads it. The data is kept in your user cache folder.

   ```sh
   go run ./cmd/dev-postgres
   ```

3. In another terminal, load `.env`.

   PowerShell:

   ```powershell
   Get-Content .env | Where-Object { $_ -match '^\w+=' } | ForEach-Object { $name, $value = $_ -split '=', 2; Set-Item "env:$name" $value }
   ```

   Bash:

   ```sh
   set -a; . ./.env; set +a
   ```

4. Create the tables and the first administrator, then run the API on http://localhost:8090.

   ```sh
   go run ./cmd/overstock-api migrate
   go run ./cmd/overstock-api create-admin ana "Ana Souza"
   go run ./cmd/overstock-api serve
   ```

   `create-admin` asks for the password, which needs 10 characters or more. It works only while there is no active administrator; after that, administrators create users through the API. Use PowerShell or a Linux terminal: in Git Bash on Windows the password would be visible as you type.

`/healthz` tells whether the process runs, and `/readyz` whether it reaches the database. The contract's operations are under `/api/v1`. Those not built yet answer 501 `not_implemented`.

### Your own PostgreSQL

It must be version 18. Create two users, then point `.env` at them. The API runs as `overstock_api`, and the migrations refer to that name.

```sql
CREATE ROLE overstock_owner LOGIN PASSWORD '...';
CREATE ROLE overstock_api LOGIN PASSWORD '...';
CREATE DATABASE overstock OWNER overstock_owner;
```

## Test

The tests start their own PostgreSQL on port 54329, so stop `dev-postgres` first.

```sh
go vet ./...
go test ./...
```

On a PC with little memory, add `-p 1`. CI also runs the race detector.

## Change the contract

Changes under `/api/v1` may only add. After editing `docs/openapi.yaml`, regenerate the code and commit both:

```sh
go generate ./internal/api
npx @redocly/cli@2.99.0 lint docs/openapi.yaml
```

## Products, stock figures and orders

They come only from the ERP, every `SYNC_INTERVAL` and on demand. There is no adapter for a real ERP yet (Lexos Hub is the first one planned), so a fake reads them from the file in `ERP_FAKE_FILE`. Edit a copy of [`internal/erp/sample.json`](internal/erp/sample.json) to simulate a change, or set `"unavailable": true` to simulate an outage. The fake is made up and says nothing about how a real ERP works.

A product that disappears from the source stays as it is. Only its `active` state marks it as inactive. An order that disappears stays too; `"cancelled": true` cancels it. Orders that were already picked never change.

Picking works in volatile mode. In fixed mode, reading or picking an order answers 501 `not_implemented`.

## Sign-in

- The app sends `Authorization: Bearer <token>`. The web uses the `__Host-overstock_session` cookie, which browsers accept only over HTTPS or on `localhost`.
- Serve the web and the API from the same address. In development, proxy `/api` from the web's dev server.
- After 10 failed attempts for one username, sign-in with it is refused for up to 15 minutes.

If the only administrator forgets the password, someone with access to the database can recover. Deactivate that user, then run `create-admin` with a **new** username:

```sql
BEGIN;
UPDATE users SET active = false, version = version + 1 WHERE username = 'ana';
DELETE FROM sessions WHERE user_id = (SELECT id FROM users WHERE username = 'ana');
COMMIT;
```

The new administrator can then set a new password for the old user and activate it again.

A new operation needs an entry in `allowedRoles` and, once it works, in `built`, both in `internal/server/server.go`. A test compares the roles with `x-roles` in the contract.

## Layout

| Path | Holds |
|---|---|
| `cmd/overstock-api` | The program: `serve`, `migrate` and `create-admin` |
| `cmd/dev-postgres` | PostgreSQL for development |
| `docs` | The contract |
| `internal/api` | Code generated from the contract. Do not edit |
| `internal/erp` | The interface to the ERP, and the fake |
| `internal/server` | HTTP handlers and rules |
| `internal/devdb` | PostgreSQL for development and tests |
| `migrations` | Database schema, as goose SQL files |

The log is JSON on standard output. Each request has an ID, also sent as `X-Request-Id` and in every error.
