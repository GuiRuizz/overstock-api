# 2. Projection: 300 companies

About 3,000 users. **Nothing on this page is built.** The [sizes](README.md#sizes-used) are assumptions.

![300 companies on AWS](2-300-companies.excalidraw.svg)

The idea: keep one program and one database, run several copies of the API, and move the sync to its own process.

## On AWS

| Part | Choice | Why |
|---|---|---|
| Address | CloudFront, with the web in S3 and `/api` going to the load balancer | The web and the API share one address, as the session cookie needs |
| API | ECS Fargate, 3 to 6 tasks in two zones | No servers to maintain. One task or one zone can fail |
| Sync | The same image as a second ECS service, 2 tasks | A slow ERP does not slow the API |
| Database | RDS for PostgreSQL 18, Multi-AZ | The same version as today. A standby takes over by itself |
| Photos | S3 | The same protocol as MinIO |
| Region | São Paulo, `sa-east-1` | Close to the users, and the data stays in Brazil |

**Not used:** Kubernetes, which needs more care than two services justify. A message broker, because `sync_runs` already works as a queue. RDS Proxy, because a few tasks with fixed pools need few connections, and `SET` pins its connections.

## Changes in the code

In this order. The first five are needed before a second process runs.

1. **Sync workers.** Each one takes an open run with `FOR UPDATE SKIP LOCKED`. A run left by a stopped worker is closed after a time limit, not at start.
2. **Separate commands** for the API and the sync, from the same program.
3. **Sign-in attempts in PostgreSQL.**
4. **Live updates.** `NOTIFY` in the transaction of the change, one `LISTEN` connection per API task, and server-sent events to the screens.
   - The server's 30-second `WriteTimeout` must not apply to this stream.
   - A message every 15 seconds keeps the stream open. By default CloudFront ends it after 30 seconds of silence, and the load balancer after 60.
5. **IAM role for S3.** `internal/photos` accepts only fixed keys today.
6. **Indexes that start with `warehouse_id`** on `placements`, `locations`, `stock_movements` and `sync_runs`, and a cleanup of old runs.
7. **Session expiry written at most once a minute** for each session.
8. **Incremental import**, asking the ERP only for what changed, if the ERP allows it. A full import still runs once a day. Whether Lexos Hub allows it is unknown.
9. **A container image**, which does not exist yet.

## Security

- **Network.** Only CloudFront is public. The load balancer is private, through a CloudFront VPC origin. The tasks and the database have no public address.
- **Host header.** CloudFront must pass it on, because the check against other sites can compare it with `Origin`.
- **WAF.** Rate limits by address, stricter on `/api/v1/auth/login`, and the AWS managed rules.
- **Row-level security** in PostgreSQL, as a second barrier between companies. The API sets the company in each transaction, and a query that forgets the filter returns nothing. The cost: reads that run outside a transaction today need one, and sign-in, sync and the superadmin need their own policies.
- **Secrets.** Database passwords in Secrets Manager. ERP credentials encrypted with a KMS key, one record per company.
- **Access.** One IAM role for each service, with only what it uses. GitHub Actions signs in with OIDC, without stored keys. People sign in with SSO and MFA.
- **Records.** CloudTrail on. Logs never hold tokens, as today.

## Reliability

Proposed targets, to agree with the first customers:

| | Target |
|---|---|
| Availability | 99.9% a month, about 43 minutes of failure |
| Data lost in a disaster, at most | 5 minutes, with point-in-time recovery |
| Time to restore, at most | 4 hours |

- Copy the backups to another AWS account, and test a restore every three months.
- Migrations add first and remove in a later release, so the previous version can return.
- Alarms: error rate, the 95th percentile of response time, database CPU and connections, and the age of the last successful sync by company.
- The infrastructure is written as code, so stage 3 can repeat it.

## Cost

About **US$ 1,020 a month**, or US$ 3.40 for each company. On-demand prices for São Paulo from the AWS price list on 2026-12-30, with 730 hours and without taxes.

| Item | US$ a month |
|---|---|
| API, 3 ARM tasks of 1 vCPU and 2 GB | 149 |
| Sync, 2 ARM tasks of 0.5 vCPU and 1 GB | 50 |
| `db.r8g.large` Multi-AZ, 2 vCPU and 16 GB | 555 |
| 200 GB of gp3 storage, Multi-AZ | 88 |
| Load balancer, with 2 capacity units | 41 |
| NAT gateways, 2 | 136 |

**Not included:** CloudFront, WAF, S3, logs, backups beyond the free amount, traffic, support and test environments. The sizes are estimates until a load test confirms them.

The history grows by about 120 million rows a year. At 1 KB each with indexes, an estimate, that is 120 GB.

## Start small

The first customer does not need all this. The same design fits in one ARM task of 0.5 vCPU, `db.t4g.small` in one zone and one NAT gateway, for about **US$ 180 a month**. It accepts a short stop during a release or a failure.

That version runs with one process, so it needs only items 5 and 9 above. It also needs the adapter for the real ERP.
