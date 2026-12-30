# overstock-api

Overstock API: business rules, data, ERP sync and live updates.

Written in Go. The OpenAPI contract in [`docs/openapi.yaml`](docs/openapi.yaml) is its single source.

Part of Overstock, with `overstock-api`, `overstock-web` and `overstock-app`. Changes reach `main` through pull requests.

## Run locally

You need Go; the version in `go.mod` is downloaded if yours is older. Docker is only needed for [photos](#photos).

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

4. Create the tables and the superadmin, then run the API on http://localhost:8090.

   ```sh
   go run ./cmd/overstock-api migrate
   go run ./cmd/overstock-api superadmin ana "Ana Souza"
   go run ./cmd/overstock-api serve
   ```

   `superadmin` asks for the password, which needs 10 characters or more. Sign in with it on the web to register a company with its first administrator. Run it again to replace the name and password of the superadmin. Use PowerShell or a Linux terminal: in Git Bash on Windows the password would be visible as you type.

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

They come only from the ERP, every `SYNC_INTERVAL`, on demand and when the ERP calls the webhook. An administrator connects the ERP of the company on the web, under Configurações. Nothing is ever written to the ERP.

| ERP | How it is read | Orders that are ready to pick |
|---|---|---|
| SAP Business One | Service Layer, version 2 | Approved, with something left to deliver |
| SAP S/4HANA | `API_PRODUCT_SRV`, `API_MATERIAL_STOCK_SRV`, `API_SALES_ORDER_SRV` | Lines of the plant without a delivery, in orders without a delivery block |
| TOTVS Protheus | `genericQuery` on SB1, SB2 and SC9 | Released by credit and stock, and not invoiced |
| Oracle Fusion Cloud | `itemsV2`, `inventoryOnhandBalances`, `salesOrdersForOrderHub` | Lines in `AWAIT_SHIP` |

**These adapters follow the public documentation, and the tests use servers that imitate it.** Only S/4HANA was tried on a real system: the public test system of SAP, `https://sandbox.api.sap.com/s4hanacloud`, plant `1010`, with a free API key. Try the others before a customer depends on them. Lexos Hub has no adapter, because its documentation is only open to registered developers.

- An order with a line that is not in whole units of the product stays out, and the log says how many did.
- An order that is no longer ready in the ERP is cancelled here. If it comes back, it is a new order. Orders that were already picked never change.
- When the ERP, its address or its company changes, products with the same SKU code stay the same product, with their places. The others become inactive, and open orders are cancelled.
- A sync can take up to 20 minutes. After a long one, the next one waits for at least half of `SYNC_INTERVAL`. A page that fails is tried again twice.
- An ERP can limit the number of calls. The test system of SAP has a small quota and then answers 500, so use a `SYNC_INTERVAL` of an hour or more with it.
- The API only connects to public addresses, over HTTPS with a valid certificate.
- The credentials are encrypted with `ERP_CREDENTIALS_KEY`, which must not be kept with the database. Without the key, no ERP can be connected. If it is lost or replaced, every company must connect again.

Companies that connected no ERP get the data of the file in `ERP_FAKE_FILE`, if it is set. Edit a copy of [`internal/erp/sample.json`](internal/erp/sample.json) to simulate a change, or set `"unavailable": true` to simulate an outage. Do not set it in production. In the fake, an order that disappears stays as it is, and `"cancelled": true` cancels it.

A product that disappears from the source stays as it is. Only its `active` state marks it as inactive.

In fixed mode, starting an order reserves its units (`reservations`). A reservation belongs to the picking session: it ends when the order is completed, released or cancelled, and stops counting 2 hours after the last change.

## Companies

Each company is one row of `warehouses`, and every table refers to it. An administrator or stock staff only reaches the rows of their own company: every query must filter by `currentSession(ctx).user.Warehouse.Id`, and `TestCompaniesDoNotReachEachOther` must cover each new operation that takes an ID.

There is one superadmin, who registers companies, manages their users and answers their support messages, but cannot see the stock, orders or counts of a company. A deactivated company keeps its data, and nobody from it can sign in. Only a company that was never used can be deleted.

The fake ERP gives the same products and orders to every company that connected no ERP.

## Photos

The photo of a company and those in support messages are JPEG files in an object storage that speaks the S3 protocol. The database only holds their IDs. The bucket is private and only the API reaches it, so the API decides who sees each photo. Without the storage, photos answer 503 `photos_unavailable` and everything else works.

For development, MinIO in Docker matches `.env.example`:

```sh
docker run -d --name overstock-minio --user root --restart unless-stopped -p 127.0.0.1:9100:9000 \
  -e MINIO_ROOT_USER=overstock -e MINIO_ROOT_PASSWORD=overstock-dev \
  -v overstock-minio:/data cgr.dev/chainguard/minio:latest server /data
```

The API creates the bucket in `S3_BUCKET` with the first photo. In production, use other credentials, limited to that bucket, and back it up together with the database.

The MinIO project stopped publishing its free edition, and this image is built by Chainguard. Any other S3 storage works by changing the `S3_` variables.

`internal/photos` is tested only against a real storage. With the one above, set `S3_TEST_ENDPOINT`, `S3_ACCESS_KEY` and `S3_SECRET_KEY` and run `go test ./internal/photos`.

## Sign-in

- The app sends `Authorization: Bearer <token>`. The web uses the `__Host-overstock_session` cookie, which browsers accept only over HTTPS or on `localhost`.
- Serve the web and the API from the same address. In development, proxy `/api` from the web's dev server.
- After 10 failed attempts for one username, sign-in with it is refused for up to 15 minutes.

The superadmin can set a new password for any user of a company, on the web under Empresas. `create-admin` does the same from the server for a company left without an active administrator. If the superadmin forgets their own, run `superadmin` again.

A new operation needs an entry in `allowedRoles` and, once it works, in `built`, both in `internal/server/server.go`. A test compares the roles with `x-roles` in the contract.

## Layout

| Path | Holds |
|---|---|
| `cmd/overstock-api` | The program: `serve`, `migrate`, `superadmin` and `create-admin` |
| `cmd/dev-postgres` | PostgreSQL for development |
| `docs` | The contract, and the [system design](docs/architecture/README.md) today and for growth, and [screenshots](docs/screenshots/README.md) |
| `internal/api` | Code generated from the contract. Do not edit |
| `internal/erp` | The interface to the ERPs, their adapters, and the fake |
| `internal/photos` | The storage of the photos |
| `internal/server` | HTTP handlers and rules |
| `internal/devdb` | PostgreSQL for development and tests |
| `migrations` | Database schema, as goose SQL files |

The log is JSON on standard output. Each request has an ID, also sent as `X-Request-Id` and in every error.
