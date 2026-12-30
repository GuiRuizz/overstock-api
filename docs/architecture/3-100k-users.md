# 3. Projection: more than 100,000 users

About 10,000 companies of 10 users. **Nothing on this page is built.** The [sizes](README.md#sizes-used) are assumptions.

![More than 100,000 users on AWS](3-100k-users.excalidraw.svg)

The idea: do not make one system ten times larger. Repeat stage 2 as **cells**. Each cell is complete, with its own API, sync, database and photos, and serves up to 1,000 companies. No company needs data from another, so they divide cleanly.

## Why cells

| Option | For | Against |
|---|---|---|
| **Cells** (proposed) | A failure or a bad release reaches one cell. Growth repeats a size already tested | Sign-in and the superadmin must work across cells |
| One larger database | No change in the code | Has a maximum size, and one failure stops everyone |
| Split the tables of one system over several databases | One address for all data | Every query and migration becomes harder, and failures are still shared |
| One database per company | The strongest isolation | 10,000 databases to migrate and pay for |
| Microservices | Teams release on their own | Stock changes need one transaction. There is one small team |

## How a request finds its cell

1. At sign-in, the directory service looks up the username in DynamoDB. Usernames are already unique across companies.
2. It passes the sign-in to the right cell, which checks the password. The directory never stores passwords.
3. The session token starts with the code of its cell. Clients treat the token as opaque, so installed apps keep working.
4. For every other request, a CloudFront function reads that code and chooses the cell. The code only gives the route: the cell still checks the session.

If the directory stops, nobody can sign in, but everyone already signed in keeps working.

## Inside a cell

What changes from stage 2:

- **Valkey** for live updates and rate limits, if `LISTEN / NOTIFY` proves to be too slow. PostgreSQL stays the only source of truth, and losing Valkey loses no data.
- **History in monthly partitions.** `stock_movements` uses `uuidv7` IDs, which are in time order, so it can be divided by ID. Parts older than 24 months go to S3. The period is a proposal, to check against legal duties.
- **Sync workers scale with the queue**, with a limit of requests for each ERP. If an ERP offers webhooks, they replace most of the scheduled imports.
- **Photos straight from S3**, through short-lived links that the API signs after it checks access.
- **A read replica** only if reports start to slow picking.

One cell at its limit takes about 670 requests and 125 picks a second. A load test must prove it before the second cell opens.

## Changes in the code

1. The code of the cell in the session token.
2. The directory service: usernames, companies and their cells.
3. The superadmin panel reads companies and support messages from every cell.
4. A tool that moves a company to another cell. Its users stop for a few minutes and sign in again.
5. Partitions and the archive of the history.

## Security

Everything from stage 2, and:

- **One AWS account for each cell**, so a leaked permission does not reach the others. Security records and backups are in separate accounts.
- **GuardDuty and Security Hub** in all accounts, and SSO as the only way in for people.
- **One KMS key for each cell.** A dedicated cell can use a key of the customer.
- **LGPD.** Keep storing no customer data from orders. Define how long user data is kept, and how a company's data is exported and deleted. A backup copy outside Brazil needs a legal check first.
- **An outside security test** every year.

## Reliability

Proposed targets: 99.95% a month, at most 5 minutes of data lost, and 1 hour to restore one cell.

- Releases reach one cell first, then the others in waves. A rise in errors stops them.
- Encrypted backups go to a second Region. Running in two Regions at the same time is not proposed: the cost and the work are high, and cells already limit each failure.
- Usage by company shows who is close to the limits, and who should move.

## Flexibility

| Need | Answer |
|---|---|
| A large customer wants its own environment | A dedicated cell from the same template |
| Customers in another country | A cell in that Region |
| Another ERP | A new adapter in `internal/erp` |
| Integrations for customers | Events saved in the same transaction as the change, then sent as webhooks |
| Leaving AWS | The cells use containers, PostgreSQL, Valkey and S3. Only the routing, the directory and the secrets need new work |

## Cost

About **US$ 2,420 a month for each cell**, so US$ 24,200 for ten, or US$ 2.40 for each company. The same prices and exclusions as in [stage 2](2-300-companies.md#cost). The directory and the security services are also not included.

| Item, for one cell | US$ a month |
|---|---|
| API, 6 ARM tasks of 1 vCPU and 2 GB | 298 |
| Sync, 4 ARM tasks of 0.5 vCPU and 1 GB | 99 |
| `db.r8g.xlarge` Multi-AZ, 4 vCPU and 32 GB | 1,110 |
| 1 TB of gp3 storage, Multi-AZ | 438 |
| Valkey, 2 `cache.m7g.large` nodes | 263 |
| Load balancer, with 6 capacity units | 73 |
| NAT gateways, 2 | 136 |

Reserved capacity lowers this once the use is steady.

## Sources

Read on 2026-12-30:

- [Cell-based architecture](https://docs.aws.amazon.com/wellarchitected/latest/reducing-scope-of-impact-with-cell-based-architecture/what-is-a-cell-based-architecture.html)
- [Choosing the origin in a CloudFront function](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/helper-functions-origin-modification.html)
- [CloudFront VPC origins](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/private-content-vpc-origins.html) and [timeouts](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/DownloadDistValuesOrigin.html)
- [Load balancer idle timeout](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/edit-load-balancer-attributes.html)
- [Row-level security for shared databases](https://aws.amazon.com/blogs/database/multi-tenant-data-isolation-with-postgresql-row-level-security/)
- [RDS Proxy pinning](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/rds-proxy-pinning.html)
- [PostgreSQL 18 on RDS](https://aws.amazon.com/about-aws/whats-new/2025/11/amazon-rds-postgresql-major-version-18)
- [AWS price list](https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/index.json)
