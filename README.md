# Drydock

Drydock runs a PostgreSQL migration on a throwaway copy of your schema and reports what it does: which locks it takes, which queries have to wait, what it reads and rewrites, and how long that would take at the size of production. Then it writes a safer version and tests that in the same way. It is written in Go and uses only the standard library.

![The report of a migration: two findings, and a timeline on which every query on two tables waits while an index is built](docs/report.png)

This migration adds an empty column to `customers`, which takes a millisecond, and then builds an index on `orders`. Both run in one transaction, so nobody can read `customers` until the index on the other table is done. No rule about one of the two statements would say that. It shows when you run them.

## Try it

You need Go 1.27 and PostgreSQL 14 or newer, installed but not running. Drydock starts a server of its own in a temporary folder, and removes it afterwards.

```sh
git clone https://github.com/MohamedElGourany/drydock
cd drydock
go run ./cmd/drydock demo
```

This takes about two minutes. It runs twelve migrations of an invented shop that are not what they look like. Here are three of them:

```
longer-text
  Looks dangerous: the type of a column with millions of values changes.

    ALTER TABLE orders ALTER COLUMN status TYPE varchar(40);

  Fine for a table of any size: it takes under 1 ms.
  But with a long query open, it waits, and everyone behind it: INSERT orders waited for
  410 ms.

shorter-text
  Looks the same, in the other direction.

    ALTER TABLE orders ALTER COLUMN status TYPE varchar(16);

  Nobody can read or change orders for 5.5 s to 2 min.
  It reads all of orders twice; writes orders anew; builds orders_customer, orders_pkey.
  A safer version was tested: same schema, same data, and the longest block is 82 ms.

time-zone
  The same statement twice. Only the time zone of the session is another one.

    SET timezone = 'UTC';
    ALTER TABLE customers ALTER COLUMN created_at TYPE timestamptz;
    ALTER TABLE customers ALTER COLUMN created_at TYPE timestamp;
    SET timezone = 'Europe/Zurich';
    ALTER TABLE customers ALTER COLUMN created_at TYPE timestamptz;

  Nobody can read or change customers for 1.2 to 8.8 s.
  Statement 5 reads all of customers twice; writes customers anew; builds customers_pkey.
  A safer version was tested: same schema, same data, and the longest block is 54 ms.
```

`go run ./cmd/drydock demo bigint` shows everything about one of them, and `-html report.html` writes the page above.

## Use it

```sh
go build -o bin/drydock ./cmd/drydock

bin/drydock check db/migrations                      # the newest migration of a folder
bin/drydock check -since origin/main db/migrations   # those that a branch adds
bin/drydock check -schema structure.sql change.sql   # one file, on top of a dump
bin/drydock check -config examples/shop/drydock.json -last 2 -html report.html
```

It reads plain SQL folders and the layouts of Flyway, golang-migrate, Prisma, Drizzle, goose and dbmate, and runs each file in the transaction that its tool would use. For Rails, use `-schema db/structure.sql` with the new statements in a file.

| Flag | |
| --- | --- |
| `-rows orders=5000000` | how large a table is in production. Without it, 1,000,000 rows are assumed, and the report says so |
| `-stats file` | the sizes of all tables, from `drydock snapshot` |
| `-queries file` | queries of your application, to run next to the migration |
| `-max-blocking 500ms` | how long a query may have to wait |
| `-html`, `-markdown`, `-json`, `-sarif` | write a report to a file |
| `-write-safe folder` | write the safer versions as SQL files |
| `-fail-on warning` | exit with 1 also for warnings |

**Sizes of production.** Only one command ever connects to a real database, and you have to run it on purpose:

```sh
DATABASE_URL=postgres://... bin/drydock snapshot     # writes drydock.stats.json
```

It reads the catalog and `pg_stats` in one read-only transaction with short timeouts. It does not read tables, and it leaves out the two columns of `pg_stats` that contain copies of real values. Commit the file, and CI needs no access to production.

**Exceptions** go into `drydock.json`, with a reason. When they stop matching anything, the report says so.

```json
{
  "migrations": "db/migrations",
  "stats": "drydock.stats.json",
  "allow": [
    { "rule": "blocks-writes", "migration": "0042_*", "table": "audit_log", "reason": "written at night only", "until": "2027-03-31" }
  ]
}
```

`drydock rules` lists what can be found.

**In a pull request**, the action comments what the new migrations do, and updates its comment on every push:

```yaml
on: pull_request
permissions:
  contents: read
  pull-requests: write
jobs:
  migrations:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v4
      - uses: MohamedElGourany/drydock@main
        with:
          path: db/migrations
          stats: drydock.stats.json
```

The script behind it is tested here with a stand-in for GitHub. It has not run in a real pull request yet.

## The safer version

For a finding, Drydock writes the steps for this very table. This is what it makes of `ALTER TABLE orders ALTER COLUMN note SET NOT NULL`:

```sql
SET lock_timeout = '2s';
ALTER TABLE public.orders ADD CONSTRAINT orders_note_present CHECK (note IS NOT NULL) NOT VALID;
SET lock_timeout = 0;
ALTER TABLE public.orders VALIDATE CONSTRAINT orders_note_present;
SET lock_timeout = '2s';
BEGIN;
ALTER TABLE public.orders ALTER COLUMN note SET NOT NULL;
ALTER TABLE public.orders DROP CONSTRAINT orders_note_present;
COMMIT;
```

There are recipes for indexes (also on partitions), unique, foreign, primary and check constraints, `NOT NULL`, columns with volatile defaults, other types (also of a primary key that other tables refer to), renamed columns and tables, partitions, large updates and deletes, and more.

The recipes are well known. The point is that a version is only shown after it has passed these tests:

- It leaves the same schema as the original, compared object by object, and the same content in every column.
- It takes no lock that keeps queries out for longer than the limit.
- Next to an application, no query waits for longer than the limit.
- If a trigger keeps two columns in step, rows written between the steps end up right.
- If a rename needs a deployment in between, the queries of the old code still work before it.

If there is no better way, as for a stored generated column, it says that.

## How far off are the times?

The migration runs with 1,000, 20,000 and 200,000 made-up rows. For larger tables, the time is a guess, and it comes as a range. To see how good it is, [a trial](internal/check/trial_test.go) makes the guess for 3,000,000 rows and then runs the statement at that size:

```
with 3,000,000 rows                       estimated range     middle   measured
create an index on numbers                630 ms to 3.6 s      1.5 s      2.0 s
create an index on text                       2.6 to 13 s      5.9 s      3.0 s
set not null                                 94 to 790 ms     270 ms     270 ms
add a foreign key                         290 ms to 1.7 s     700 ms      1.1 s
int to bigint, with two indexes              1.5 to 9.2 s      3.7 s      6.8 s
change every row                               10 to 51 s       23 s       31 s
```

(`DRYDOCK_TRIAL=3000000 go test -run TestTrial -v -timeout 30m ./internal/check`, on 2 virtual cores shared with other work.) This says how well it extrapolates on the same machine, 15 times beyond what it had measured. It says nothing about your server, which has other disks, a full cache, and other things to do. Take the numbers as "a moment" or "minutes", not as a promise.

## How it works

```mermaid
flowchart LR
  S[Older migrations or a dump] --> C[Copy of the schema]
  C --> R[Made-up rows in three sizes]
  R --> I[Inspect: stop after each statement, look at locks, try queries]
  R --> T[Time: run it alone]
  R --> L[Load: run it next to an application]
  R --> Q[Queue: the same with a long transaction open]
  I & T & L & Q --> F[Findings]
  F --> A[Safer version] --> I
  F & A --> O[Report]
```

| Where | What |
| --- | --- |
| [`internal/observe`](internal/observe) | the runs: locks, queries, timing |
| [`internal/check`](internal/check) | puts the runs together, judges, estimates |
| [`internal/advise`](internal/advise) | the recipes |
| [`internal/datagen`](internal/datagen) | made-up rows that respect keys and checks |
| [`internal/catalog`](internal/catalog) | reads and compares schemas |
| [`internal/cluster`](internal/cluster) | throwaway databases, and nothing else |
| [`internal/pgwire`](internal/pgwire) | a client for the PostgreSQL protocol, with SCRAM and TLS |
| [`internal/sqltext`](internal/sqltext) | splits files into statements |

[DESIGN.md](DESIGN.md) explains the hard parts, and why your real database is safe.

## Other tools

- [squawk](https://github.com/sbdchd/squawk) and [strong_migrations](https://github.com/ankane/strong_migrations) check the text of a migration against rules. That takes milliseconds and needs no database. Use one of them if you want quick feedback in the editor, or for Rails migrations in Ruby, which Drydock cannot read. They do not know how large a table is, or what else is in the transaction.
- [Eugene](https://github.com/kaaveland/eugene) is the closest relative: `eugene trace` runs a migration on a temporary server and reports the locks and rewrites of each statement. [pgfence](https://github.com/flvmnt/pgfence) has a similar mode. Drydock adds made-up rows, queries that really wait, times, and advice that is tested. If locks and rewrites are all you need, Eugene is faster.
- [pgroll](https://github.com/xataio/pgroll) carries out migrations in the expand and contract way, with both versions of the schema available as views. Use it if you want a tool to run such changes for you. Drydock only tests and advises, and works with the tool you have.
- [Atlas](https://atlasgo.io) manages schemas as code, plans migrations and has checks for them. Use it if you want to change how you handle schemas altogether.

## Limits

- **It runs the SQL that you give it**, as a superuser of its own temporary server. A migration can start programs on that machine. Treat it like the tests of a pull request: do not run it for strangers with secrets at hand.
- The tests pass with PostgreSQL 14, 15, 16, 17 and 18, and CI runs them on all five. What is new in 18 is not made use of: the advice does not know that a foreign key on a partitioned table can be `NOT VALID` there, and the names that `NOT NULL` constraints now have are not compared. The times above come from 16.
- The rows are made up. A migration that fails on real data can pass here, so the report has queries to look for such rows. A statement that changes only rows with a rare value may find none.
- Checks with regular expressions, some types, and partitions by several columns or by text are too much for the generator. The table then stays empty, and the report says so. An expression in `columns` of `drydock.json` helps.
- Locks of statements outside of transactions are sampled every 2 ms, so a shorter one can be missed.
- There is no traffic like yours. The queries are simple ones by primary key, and those that you add.
- Extensions have to be installed on the machine. The temporary server needs Unix. For anything else, `-server` uses a server of yours, on which Drydock only creates databases with random names. Do not use production for that, because of the load.
- Placeholders of Flyway and includes of psql are not supported.
- It has never been used in production.

## Development

```sh
go test ./...            # starts temporary servers, takes about five minutes
go test -race -p 1 -timeout 25m ./...
go test -run '^$' -fuzz FuzzSplit -fuzztime 1m ./internal/sqltext
DRYDOCK_TEST_SERVER=postgres://... go test -p 1 ./...    # with a server of yours, for example another version
```

MIT licensed. The font in the HTML report is [Barlow Semi Condensed](internal/report/assets/barlow-semi-condensed.LICENSE), under the SIL Open Font License.
