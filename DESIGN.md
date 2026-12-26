# Design

This file explains the parts that are easy to get wrong, what Drydock relies on, and where it stops.

## Ask the server

Whether a migration is safe depends on things that its text does not say: the size of the table, the version of the server, the indexes, a valid check that makes a scan unnecessary, the time zone of the session, what else is in the transaction. PostgreSQL knows all of this. So Drydock runs the statement and looks at the server instead of keeping rules.

The text is used for three decisions only, and all are about how to run a file: where a statement ends, whether it is a `BEGIN` or `COMMIT`, and whether it refuses to run in a transaction. The last one is a guess that the server corrects: errors `25001` and `2D000` lead to a second try without a transaction. [A test](internal/sqltext/sqltext_test.go) sends hundreds of random mixtures of literals, comments and operators to the server as one text, and compares how many statements each side sees.

What a statement *did* comes from the catalog, before and after. A change made by a `DO` block or a function is found in the same way as any other. Renames are told from a drop and an add by the numbers (`oid`, `attnum`), which stay.

## Four kinds of runs

| Run | Rows | Question |
| --- | --- | --- |
| Inspect | the smallest size | Which locks, who is blocked, what was read, written, changed? |
| Time | each size, three times, and the largest again if a statement was slow without a reason | How long does it take, how much log does it write? |
| Load | the largest size | Who waits next to an application, and for how long? |
| Queue | the smallest size | What happens if someone else is in the way? |

One run cannot answer all. Stopping after each statement is exact and ruins the timing. Queries next to it make the timing real and noisy. Each run gets a fresh copy, made with `CREATE DATABASE ... TEMPLATE`, so all begin with the same bytes.

### Inspect

A statement that would be its own transaction is put into one by hand, and the run stops before the `COMMIT`. Locks on tables are kept until the end of the transaction, so at this point *everything* the statement locked is still there to see in `pg_locks`, from another session. Nothing depends on being quick enough.

The exceptions are statements that manage transactions themselves, such as `CREATE INDEX CONCURRENTLY`. They are watched with a sample every 2 ms, here and again in the load run, where they take longer. For these, a shorter lock can be missed. A sample can also be late: on a busy machine, the answer may show a lock of the statement before. So the time of the question and the time of the answer are both kept. A lock was certainly there from the first answer to the last question that showed it, and it is only blamed on a statement if that time, or a whole sample, lies within the statement. Not every lock lasts for the whole statement either. `VACUUM` needs an exclusive one for a moment, to cut off empty pages, so the share of the time is measured as well. And `REINDEX CONCURRENTLY` locks the old indexes exclusively before it removes them, when it has already waited until nobody uses them. A lock on an index that is gone afterwards does not count.

The queue run makes up for a part of what sampling misses: with a long transaction in the way, `CONCURRENTLY` stands still in the middle, and the queries show that nobody waits behind it.

Only relations that were committed before the migration count. They are looked up from the other session, which cannot see anything else. So locks on a new table never lead to a finding.

While the transaction is open, each query of the pretended application tries to run. Then the server is asked, with `pg_blocking_pids`, whether it waits for the migration. That is a fact and not a conclusion from a table of lock modes. The table exists too, to explain *which* lock is in the way, and [a test](internal/lockmode/lockmode_test.go) checks all 64 pairs against the server. Queries that wait are cancelled, and all of them are rolled back.

How much was read comes from the counters that the server keeps for each transaction, `pg_stat_xact_all_tables`, which also count the scans inside of `ALTER TABLE`. A rewrite is a new file (`relfilenode`) under the same `oid`.

### Load and queue

In the load run, each query has a session and repeats itself with a pause. A call only counts as waiting if the monitor saw it in `pg_blocking_pids` behind the migration. A call that was slow because the machine is busy is not blamed on anyone.

The queue run is about the least known way to stop an application. Locks are handed out in order. If a report has been reading a table for a while, an `ALTER TABLE` has to wait for it, and every query that comes later waits behind the `ALTER TABLE`, although it would get along with the report. The statement takes a millisecond, the outage as long as the report. In this run, a transaction has read from the tables before each step (or, for locks that only conflict with writes, holds the lock that a write takes), and goes away after the migration has waited for 400 ms.

This run sometimes ends in a deadlock, when a migration locks two tables and a query takes them in the other order. That is not an accident of the test but one of the things that happen in production, so it is reported.

## Made-up rows

Every value is computed by the server from the number of its row. That has three advantages. It is fast, as the rows never travel. It is repeatable. And foreign keys need no lookups: row 7 of `orders` belongs to customer `h(7)`, and the key of that customer is computed from `h(7)` with the expression that made the customer.

**Unique keys.** If one column of the key can tell all rows apart, it takes the row number. If not, as in a table that joins two others, the row number is written in a number system with one digit for each column, and the number of parents as the base. Different numbers have different digits, so no pair comes twice. When the digits run out, the table gets fewer rows, and the report says so.

**The future.** A migration that adds a unique key would fail on random data, and that would say nothing. So it runs on empty tables first, and the constraints it leaves behind are respected when rows are made: there are no duplicates, no NULLs and no orphans where it is going to forbid them. The price is that Drydock cannot find real rows that break the new rule. That is why the report has queries for them.

**Checks.** The most common conditions are read: lists, bounds, lengths, dates. For anything else, a thousand rows are tried. If some pass, more are made and filtered. If none does, columns that may be NULL become NULL. If that does not help, the table stays empty, and this is a finding of its own.

After filling, `VACUUM ANALYZE` runs. Otherwise the first statement to read the table would set the hint bits of all rows, and look slower than it is.

## Estimates

Whether a time depends on the size is decided by what the statement did (it read, rewrote or indexed a table), or by a clear growth of the times. Then a line is fitted through the fastest run of each size, by the least squares of the relative error. For indexes, which sort, it runs over *n* log *n*. The factor from the largest size to production is the same for all tables of the migration, because their sizes are kept in proportion.

The range is a rule of thumb: a factor of 1.3 both ways, times 1.6 for each factor of ten beyond what was measured, times the error of the fit. It is **not** a confidence interval. Three points cannot know about a table that no longer fits into the cache. The README has a trial of how far off it was.

The temporary server runs with `fsync=off`, so the time to flush the log to a disk is missing. The volume of the log is reported instead, since that is what a disk, a replica or a backup has to cope with. `wal_level` is `replica`, as with `minimal` a rewrite would not be logged at all.

A finding is about a *window*, from the statement that takes a lock to the end of its transaction. Its length is the sum of the estimates in between. This is how a quick statement at the beginning and a slow one at the end add up to an outage.

## The safer version

The recipes work on the difference between two schemas. For a statement that changes a table, everything that changed is written again as steps of its own, from the definitions in the catalog. If one part has no recipe, the statement stays as it is, and the reason is reported.

**What makes the advice trustworthy is not the recipe but the test.** These are the conditions, each checked by running it:

1. The schema at the end equals that of the original, over all objects in the catalog. The order of columns may differ, and the report then says so.
2. The content of each column has the same checksum, by primary key. The original runs twice. Where two runs of the same thing differ, as with random defaults, the column cannot be compared, and the report names it.
3. No lock window is estimated above the limit, and no measured wait is above it.
4. Where a trigger keeps two columns in step, an application inserts and updates rows after every step up to the swap. At the end, the content is the same as if all of that had happened before the original.
5. If there are two parts with a deployment in between, the queries of the old code work after the first part.

This found mistakes in my own recipes. Attaching a partition needs a check, so that the rows are not read under the lock. My recipe had that, and still blocked, because the server also builds the indexes that the parent has and the partition lacks. And a trigger that converts a `timestamp` to a `timestamptz` uses the time zone of whoever writes, not the one of the migration, so it now has a fixed one.

Condition 4 covers a few rows and one session. It does not prove the absence of races.

**Swapping a column** is the largest recipe, for a new type. Add a second column, keep it in step with a trigger, fill it in batches, build its indexes with `CONCURRENTLY`, add its constraints as `NOT VALID` and validate them. Then, in one short transaction: drop the old column, rename the new one, hand over the sequence, and turn the index into the primary key. Foreign keys of other tables move over as `NOT VALID` and are validated afterwards.

**Batches** go along the primary key with plain ranges. A condition such as `$1 IS NULL OR id > $1` would be shorter, but once the server switches to a generic plan, each batch would read the whole table.

**Timeouts.** Steps that need a strong lock for a moment get `lock_timeout = 2s`, which limits how long others can queue behind them. Steps that block nobody get none: if `CREATE INDEX CONCURRENTLY` is interrupted, it leaves an invalid index behind.

## Why a real database is safe

- **S1.** Migrations, rows and queries only run through a `*cluster.Scratch`. Only [`cluster.Create`](internal/cluster/cluster.go) makes one, and it always creates a new database with a random name. No function takes the address of an existing database and runs a migration there.
- **S2.** Each new database gets a random mark as its comment. Every session checks the name and the mark before it is used, and `Drop` checks it again. If they do not match, nothing is run or dropped.
- **S3.** Without `-server`, the server is a new one in a private folder, reachable through a Unix socket in it and not over the network.
- **S4.** On a server of yours, statements that reach beyond a database are refused: roles, tablespaces, `ALTER SYSTEM`, server files, programs. This looks at the text, so a `DO` block can get around it. It protects against accidents, not against malice.
- **S5.** `snapshot` is the only code that talks to a database with real data. It sets `default_transaction_read_only`, opens a `READ ONLY` transaction, and has a lock timeout of 200 ms and a statement timeout of 10 s. It reads `pg_class`, `pg_stats` and, if asked, `pg_stat_statements`. It does not read `most_common_vals` and `histogram_bounds`, because these are values from rows.
- **S6.** A password has a type that prints as `[hidden]`, in every format and in JSON. Errors about addresses never repeat them.

What remains is the machine that runs Drydock: a migration is code, and on the temporary server it runs as a superuser. The README says so.

## Failure model

- *Ctrl-C or SIGTERM:* running queries are cancelled, the server is stopped and its folder removed. The server has a process group of its own, so the terminal does not kill it first.
- *`kill -9`:* the server stays. The next run finds its folder, sees that the owner is gone, checks that the process really is the server of that folder, and removes both. On a server of yours, databases named `drydock_...` stay and have to be dropped by hand.
- *A lost connection* ends the run with an error. A session is never used again after a problem with the protocol.
- *Not enough disk space* ends the run with the error of the server.

Exit code 1 means that there are findings, and 2 that something went wrong, so that CI can tell them apart.

## The wire client

There is no driver, because the project has no dependencies, and a small client can be made strict:

- SCRAM-SHA-256 with channel binding (`tls-server-end-point`) if there is TLS. The client proves the password for this very certificate, so someone in the middle cannot pass the proof on. It also checks the proof of the server, and refuses a login that skips it.
- A password in clear text is only sent over TLS.
- A server on another machine has to use TLS, unless `sslmode` says otherwise. In libpq, the default is to go on without.
- The single byte that answers a request for TLS is read straight from the socket. A buffered reader could take in what an attacker put behind it, and use it as if it had come encrypted.
- Sizes in messages are not believed. Memory grows as data arrives. A fuzz test plays a server that lies.
- After a cancel request, the client waits until the server closes that connection. By then, the signal has been sent, so it does not hit the next query.

One gap: SASLprep needs Unicode tables that the standard library lacks, so a few unusual passwords do not work.

## Deliberately not supported

- Running migrations for real. Other tools do that well.
- Copying real data. It would make the results better, and the tool something that nobody should let near production.
- Predicting the load of a real application, or the behaviour of replicas.
- Migrations in Ruby, Python or TypeScript. Let your tool print the SQL.

## Credits

- [Eugene](https://github.com/kaaveland/eugene) showed that tracing the locks of a migration on a temporary server works well.
- [strong_migrations](https://github.com/ankane/strong_migrations), [squawk](https://github.com/sbdchd/squawk), and the [notes of GitLab](https://docs.gitlab.com/development/migration_style_guide/) on avoiding downtime collected the safe ways of changing a table that the recipes follow.
- Expand and contract is described by Danilo Sato as [parallel change](https://martinfowler.com/bliki/ParallelChange.html). [pgroll](https://github.com/xataio/pgroll) keeps columns in step with triggers in a similar way.
- The [PostgreSQL manual](https://www.postgresql.org/docs/current/explicit-locking.html) on locks, the protocol and `ALTER TABLE`. RFC 5802, RFC 7677 and RFC 5929 for SCRAM and channel binding.

All code here was written for this project.
