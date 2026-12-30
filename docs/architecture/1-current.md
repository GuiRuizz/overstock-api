# 1. The system today

Checked against `main` on 2026-12-30.

![The system today](1-current.excalidraw.svg)

Nothing is deployed yet. The API, PostgreSQL and MinIO run on a development PC, and there is no container image for the API.

## Parts

| Part | What it does |
|---|---|
| Web | React single-page app for administrators, stock staff and the superadmin. It needs the same address as the API |
| App | Flutter, Android. Orders and picking. Counts are not in the app yet |
| 3D viewer | One Three.js implementation, built in `overstock-web`. The app shows it in a WebView, without network access |
| API | One Go process: HTTP, the ERP sync and an hourly cleanup |
| PostgreSQL 18 | All data of all companies, separated by `warehouse_id` |
| MinIO | Company and support photos. Only the API reaches it |
| ERP | An interface with a fake that reads a JSON file. It gives every company the same data |

## Security in place

- Session tokens are random, and the database keeps only their SHA-256. Access can be revoked at once.
- The web uses an HttpOnly, Secure, SameSite=Strict cookie. Changes sent from other sites are refused.
- Passwords use Argon2id. After 10 failed attempts, a username waits for up to 15 minutes.
- Every operation has a list of roles, and a test compares it with the contract.
- The API's database user cannot change the schema or the stock history. Migrations use another user.
- Each query filters by company, and a test checks that companies do not reach each other. The database itself does not enforce this.

## Not built yet

- Live updates (`GET /events`). Screens reload, and the support pages of the web ask again every 15 or 30 seconds.
- Picking in fixed mode, `reallocate`, and the list of items reported missing.
- An adapter for a real ERP, and a connection for each company.
- Metrics, alarms, backups and any production environment.

## What limits growth

Found by reading the code. None of it has been load tested.

| Limit | Where | Effect |
|---|---|---|
| Companies sync one after the other, and each sync imports everything | `internal/server/sync.go` | With 300 companies, each sync must average less than 1 second to finish in 5 minutes. One slow ERP can hold the others for 2 minutes |
| At start, the sync marks every open run as failed | `internal/server/sync.go` | A second process would break the runs of the first |
| Sign-in attempts are kept in memory | `internal/server/attempts.go` | Each process would count on its own, and a restart clears them |
| Nearly every signed-in request updates its session row | `internal/server/auth.go` | One database write for each read |
| `placements`, `locations` and `stock_movements` have no index that starts with `warehouse_id` | `migrations/` | Product search and history can read rows of every company. Product search adds up `placements` each time |
| `sync_runs` is never cleaned, and has no index for the latest run of a company | `internal/server/server.go`, `migrations/` | 300 companies add 86,400 rows a day |
| The connection pool uses the pgx default: 4, or the number of CPUs if higher | `internal/server/db.go` | Requests wait for a connection. `pool_max_conns` in `DATABASE_URL` changes it |
| Photos pass through the API | `internal/server/photos.go` | Uses its memory and network. Fine while photos are few |

The one-process design was a deliberate choice for the first version. ADR-001 records it.
