# System design

Three pictures of Overstock: what runs today, and two projections for growth on AWS.

| Stage | Size | Status |
|---|---|---|
| [1. Today](1-current.md) | Development only | Built, except what it marks as not built |
| [2. 300 companies](2-300-companies.md) | About 3,000 users | Projection |
| [3. More than 100,000 users](3-100k-users.md) | About 10,000 companies | Projection |

The projections are proposals, not decisions. Hosting is still an open decision in ADR-001.

## Sizes used

The first two rows come from the product specification. The owner confirmed 10 users for each company on 2026-12-30. The others are assumptions, to replace with measurements from the pilot.

| | One company | Stage 2 | Stage 3 |
|---|---|---|---|
| SKUs / locations | 5,000 / 2,000 | 1.5 million / 600,000 | 50 million / 20 million |
| Orders a day | 500 | 150,000 | 5 million |
| Users | 10 | 3,000 | 100,000 |
| Screens open at the peak, one third of users | 3 | 1,000 | 33,000 |
| Requests a second at the peak, one per screen every 5 s | 1 | 200 | 6,700 |
| Picks a day, 3 lines per order | 1,500 | 450,000 | 15 million |
| Picks a second at the peak, 3 times the average of a 10-hour day | 0.1 | 40 | 1,250 |
| ERP syncs to finish every 5 minutes | 1 | 300 | 10,000 |

This treats every company as being as large as the reference one, so real numbers should be lower.

## When to move on

Move when a measurement asks for it, not when a number of companies is reached.

| Signal | Step |
|---|---|
| The first real customer | The small version of stage 2, described in its [first step](2-300-companies.md#start-small) |
| A sync cycle takes more than half of `SYNC_INTERVAL`, or a second API process is needed | The code changes of stage 2 |
| The database stays above 60% CPU on the largest size you accept to pay for, or one failure reaching every customer is no longer acceptable | Stage 3 |
| A customer asks for its own environment | One dedicated cell of stage 3 |

## What stays the same

These choices keep the system flexible at every stage:

- **Containers, PostgreSQL and the S3 protocol.** They run on AWS, on another cloud or on one server.
- **One program with modules, not microservices.** The sync becomes a separate process of the same program.
- **ERPs behind one interface**, in `internal/erp`. A new ERP is a new adapter.
- **A contract that only adds.** Installed apps keep working through every stage.
- **The company in every row**, as `warehouse_id`. It is what allows isolation now and cells later.

## Edit the drawings

The text in the drawings is in Brazilian Portuguese. Each `.excalidraw.svg` is an image that also holds the Excalidraw scene. Open it at https://excalidraw.com, or in VS Code with the Excalidraw extension. When you export from the site, choose SVG and turn on **Embed scene**, or the file can no longer be edited.
