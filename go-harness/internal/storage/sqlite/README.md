# SQLite storage

`Open(path)` owns the database connection. `Store` saves opaque host
checkpoints, and `Store.Tasks()` persists task state, task events and the
notification outbox. The host repositories and [ADK session service](../../engine/googleadk/sessiondb)
share the pool returned by `DB()`.

Existing tables retain their `eino_` prefix for database compatibility.
WAL, `synchronous=FULL`, foreign keys, a five-second busy timeout, and immediate
transactions are enabled. The pool uses a single connection.
Transactions also fence writes across separately opened
connections. The application still owns daemon process locking and connection
ownership policy.

## Persistence contracts

- A checkpoint Set acknowledgement follows the SQLite commit.
- Google ADK owns session events and state. The harness session coordinator
  enforces one writer per session. Branch and rewind operations use the same
  transaction for ADK history and the host's session bindings.
- Older `eino_session_events` rows remain available for offline migration
  with the dual-engine release. The built-in ADK runtime checks ownership and
  pending work before opening an existing database for writes.
- Task transitions use version CAS, persistent leases and attempt fencing.
  Expiration follows each task's retry/fail policy; pending resume input and
  cancellation intent survive recoverable attempt loss.
- Creating and changing task lifecycle state writes the corresponding outbox
  entry in the same transaction. Application notification replay metadata remains
  after acknowledgement. Receipts are random opaque values whose expiry is
  checked against the persisted current lease.
- Task-event cursors capture an immutable append-position snapshot, scope to the
  database/task/direction, and remain valid after reopening the same database.
- `WaitForTaskVersion` polls committed state every 25 ms; this observes changes
  from other connections and lease expiry without relying on process-local wakeups.

The SQLite tests cover task state, task events, notification delivery and
notification writes. The notification tests advance
a local clock to expire a lease. Additional cases cover atomicity, rollback,
cross-connection CAS, reopening the database and abrupt child-process exit.

The module's SQLite driver version and toolchain are pinned by the repository's
`go.mod`. Run `go test ./internal/storage/sqlite` from `go-harness/`.
