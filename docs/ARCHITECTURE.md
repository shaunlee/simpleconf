# Architecture Overview

## Runtime paths

- Read requests (`GET /db*`, TCP `=`) are served from local in-memory state.
- Write requests (`PUT/DELETE/clone/vacuum`, TCP `+/-/</*`) go through `cluster.Apply*`.

- Tokens are checked in `internal/httpapi` and `internal/tcpapi`, before either of the above. `internal/auth` matches a key path against a token's rules.
- Watches (`GET /watch*`, TCP `~`) are woken by `internal/db` after each change to the document, so they see client writes, applied Raft log entries, peer writes and restored snapshots alike. A woken watcher reads the current value and sends it if it differs from the last one it sent.

## Cluster mode

- When `raft.enabled=true`, nodes form a Raft cluster.
- Leader applies commands through Raft log replication.
- Followers optionally forward write requests to leader when `raft.forward=true`. Node-to-node traffic uses only the Raft port: a connection that opens with the byte `F` carries forwarded writes (`internal/cluster/forward.go`), any other is hashicorp/raft's.

## Non-Raft mode

- When `raft.enabled=false`, the service can use legacy `peers` sync behavior. Queued writes go to each peer in batches over the peers protocol (`internal/peers/proto.go`), on the peers port. A connection opens with `SCP1\r\n`; one that opens with anything else is closed.
- `internal/wire` holds what both node-to-node protocols share: length-prefixed frames and the listener that splits the Raft port by first byte.

## TLS

- `internal/tlsconf` builds the settings for the client ports (`tls`) and for the Raft and peers ports (`node_tls`, where both sides present a certificate). On the Raft port TLS is below the split by first byte, so it covers Raft's connections and forwarded writes.

## Durability

- Without Raft, DB data is persisted by the `internal/db` append-only file, fsynced according to `db.fsync`.
- With Raft, the append-only file is off. The Raft log, term and vote are persisted by `internal/cluster` (`fileStore`) under `db.dir/raft`. Term and vote are fsynced on every change; log entries on every write under `raft.fsync: always` (the default), or by a background loop once a second under `everysec`. Raft's own snapshots of the document sit beside them. Raft checks every 10 to 20 seconds whether a snapshot is due; after one it drops old log entries, and only then does `fileStore` rewrite its checkpoint and empty its WAL, so between snapshots it only appends.
