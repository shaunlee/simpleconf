# simpleconf

[![test](https://github.com/shaunlee/simpleconf/actions/workflows/test.yml/badge.svg)](https://github.com/shaunlee/simpleconf/actions/workflows/test.yml)
[![codecov](https://codecov.io/gh/shaunlee/simpleconf/graph/badge.svg)](https://codecov.io/gh/shaunlee/simpleconf)
[![Go Reference](https://pkg.go.dev/badge/github.com/shaunlee/simpleconf.svg)](https://pkg.go.dev/github.com/shaunlee/simpleconf)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

simpleconf is a configuration server that holds a single JSON document and
lets clients read and write paths inside it, such as `product.name`, over HTTP
or a line-based TCP protocol. Writes go to an append-only file. Several nodes
can run as a Raft cluster.

It is meant for the small, shared settings a handful of services read often
and change occasionally: feature flags, endpoints, limits. Clients can watch a
key for changes, and tokens can be limited to parts of the document. If you
need transactions, leases, tokens that change without a restart, or data that
does not comfortably fit in memory, use etcd or Consul instead.

Authentication and TLS are off until you configure them; see
[Security](#security) before opening a port to a network you do not trust.

## Quick start

Requires Go 1.25 or later.

```bash
go install github.com/shaunlee/simpleconf/cmd/simpleconf@latest
DB_DIR=./data simpleconf
```

HTTP listens on `:23456`. Write a value, then read it back:

```bash
curl -X PUT localhost:23456/db/product.name -d '"Demo"'
curl localhost:23456/db/product          # {"name":"Demo"}
curl localhost:23456/db                  # the whole document
```

With Docker, data lives in the `/data` volume:

```bash
docker run -p 127.0.0.1:23456:23456 -v simpleconf-data:/data shonhen/simpleconf
```

That publishes the port on this machine only. `make docker` builds the same image from a checkout.

## Performance

A keyed read of the in-memory document takes about 17 ns and a write about 32
ns, whatever the document's size. Reading a whole object or array takes about
as long, except for the first read after a change inside it, which builds its
JSON text again: about 40 µs for an object of 1,000 keys. Over the network, on
one Apple M6 inside a Linux VM, a single key serves about 1M GET/s over HTTP
with 200 connections, and about 840k GET/s over TCP with 50 connections,
rising to 19.4M GET/s when each connection pipelines 64 commands.

![HTTP API throughput: simpleconf, Consul, etcd](docs/images/bench-http.svg)

![Native protocol throughput: simpleconf TCP, Valkey RESP](docs/images/bench-native.svg)

These comparisons favour simpleconf in ways that have nothing to do with its
code: by default it fsyncs once a second, while etcd and Consul fsync every
write before replying. [docs/benchmarks.md](docs/benchmarks.md) has the setup,
the caveats and the full tables.

## Key paths

A key path selects a value inside the document. Segments are separated by `.`;
a `\` escapes the next character, so a key containing a literal dot is written
`fav\.movie`.

```bash
curl -s localhost:23456/db/name.first
curl -s localhost:23456/db/friends.0.last
curl -s 'localhost:23456/db/fav\.movie'
```

Reads also accept [gjson](https://github.com/tidwall/gjson) query syntax:

| Path | Meaning |
| --- | --- |
| `friends.#` | number of elements |
| `friends.#.first` | that field from every element |
| `friends.#(age>45)` | the first element matching |
| `friends.#(age>45)#` | every element matching |
| `friends.#(age>45)#.first` | that field from every match |
| `friends.#(first%"D*")#` | `%` matches a pattern, `!%` negates it |
| `fri*`, `n?me` | `*` matches any run of characters, `?` exactly one |

Comparisons accept `==`, `=`, `!=`, `<`, `<=`, `>` and `>=`. A bare path such
as `#(first)` tests that the field exists, and `#(!first)` that it does not.
gjson's `@modifiers` and `|` pipes are not supported.

`#` and `?` cannot be used over HTTP. The key is taken from the URL path
without percent-decoding, so `%23` stays `%23` rather than becoming `#`, and
an unencoded `#` or `?` is consumed by the client as a fragment or query
string. Queries that use them work over TCP only; `*` works over both.

Writes take plain paths, with two extras from
[sjson](https://github.com/tidwall/sjson): an index past the end of an array
pads it with `null`, and index `-1` appends.

```bash
curl -s -X PUT localhost:23456/db/ports -d '[80,443]'
curl -s -X PUT localhost:23456/db/ports.5 -d '8080'
curl -s localhost:23456/db/ports      # [80,443,null,null,null,8080]
curl -s -X PUT localhost:23456/db/ports.-1 -d '9090'
curl -s localhost:23456/db/ports      # [80,443,null,null,null,8080,9090]
curl -s -X DELETE localhost:23456/db/ports.0
curl -s localhost:23456/db/ports      # [443,null,null,null,8080,9090]
```

A value is stored as the JSON text the client sent, so an integer such as
`9007199254740993` comes back with every digit.

## HTTP API

| Method and path | Does | Success |
| --- | --- | --- |
| `GET /` | the node's role and the version; the role is `leader`, `follower` or `candidate` under Raft, `peer` in peers mode, `standalone` otherwise | `200` |
| `GET /ready` | whether this node answers reads yet; see [Raft cluster](#raft-cluster) | `200 {"ready":true}` |
| `GET /db` | the whole document | `200` |
| `GET /db/:key` | the value at a key path; an empty body if there is none | `200` |
| `PUT /db/:key` | set the value at a key path; the body is raw JSON | `202 {"ok":true}` |
| `DELETE /db/:key` | delete a key path | `202 {"ok":true}` |
| `POST /clone/:from/:to` | copy one key path to another | `202 {"ok":true}` |
| `POST /vacuum` | rewrite the append-only file as one snapshot | `202 {"ok":true}` |
| `GET /watch` | stream the whole document, now and after each change | `200` |
| `GET /watch/:key` | stream the value at a key path; see [Watching](#watching) | `200` |

Writes can fail with `422` for a body that is not valid JSON, `400` for a path
that cannot be written (such as a non-numeric index into an array), `503`
while the append-only file cannot be written (see [Durability](#durability)),
and, in a Raft cluster, `409` from a follower that does not forward writes.
Reads and watches can fail with `503` on a Raft node that has just started.
With [authentication](#security) on, any request but `GET /` and `GET /ready` can fail with
`401` for a missing or unknown token and `403` for one that does not allow it.
Each error body is `{"error":"..."}`.

## TCP protocol

Set `tcp.listen` to enable it. Each command is one line; set and clone take a
second line.

| Command | Request | Reply |
| --- | --- | --- |
| whole document | `=` | `$<length>` line, then the document |
| get | `=key.path` | `$<length>` line, then the value (`$0` and an empty line if there is none) |
| set | `+key.path`, then the JSON value on the next line | `+OK` |
| delete | `-key.path` | `+OK` |
| clone | `<from.path`, then `>to.path` on the next line | `+OK` |
| vacuum | `*` | `+OK` |
| watch | `~key.path`, or `~` for the whole document | the reply to a get, now and after each change |
| authenticate | `AUTH <token>` | `+OK` |
| ping | `PING` | `+PONG` |

A failed command replies `-ERR <message>`, and a follower that does not forward
writes replies `-ERR not leader <leader http address>`.

```text
+product.name
"Demo"
+OK
=product.name
$6
"Demo"
```

Replies are flushed only when the server has no further command buffered, so a
client that sends several commands before reading gets their replies in fewer
writes.

## Watching

A watch sends the current value as soon as it opens, and the new one after
every change, whichever client or node made it. Over HTTP it is a stream of
[server-sent events](https://html.spec.whatwg.org/multipage/server-sent-events.html):

```bash
curl -N localhost:23456/watch/product
```

```text
data: {"name":"Demo"}

data: {"name":"Demo 2"}

event: missing
data:

```

The last event, of type `missing`, says that the key has no value. A line
holding only `:` is sent every 15 seconds to keep the connection alive.

Over TCP, `~product` replies as `=product` would and again after each change.
The connection then serves that watch alone; the server closes it when the
client sends anything more or closes its sending side.

A watch reports states rather than writes. When a key is written several times
in quick succession the values in between may be skipped, but the last one
always arrives. A client that lost its connection opens the watch again and
gets the current value, so it has nothing to resume from. A browser's
`EventSource` does not retry after a `503`, which a Raft node that has just
started answers, so open a new one then. A write that leaves
the value as it was sends nothing. Only plain key paths can be watched, not
queries. On a Raft follower the value is the one that follower has applied.

## Configuration

The server reads `configs/config.yml` from its working directory. The file is
optional:

```yaml
db:
  dir: data           # default /data
  fsync: everysec     # always | everysec | no
  backups: 3          # old append-only files kept after a vacuum
listen: :23456        # HTTP
tcp:
  listen: :23466      # TCP; off when unset
```

The environment variables `LISTEN`, `TCP_LISTEN`, `DB_DIR` and `AUTH_TOKEN`
override the matching settings. `PEERS_LISTEN` is used only when the file sets no
`peers.listen`.

| Key | Meaning |
| --- | --- |
| `db.dir` | data directory |
| `db.fsync` | when to fsync the append-only file; see below |
| `db.backups` | how many previous append-only files a vacuum keeps; `-1` keeps all |
| `listen` | HTTP listen address |
| `tcp.listen` | TCP listen address |
| `auth.*`, `tls.*`, `node_tls.*` | see [Security](#security) |
| `raft.*` | see [Raft cluster](#raft-cluster) |
| `peers.*` | see [Peers mode](#peers-mode) |

### Durability

The append-only file is written by a background writer that batches records, so
a burst of writes costs one write syscall rather than one per record. When the
file is fsynced is controlled by `db.fsync`:

| `db.fsync` | Survives `kill -9` | Survives power loss | Cost |
| --- | --- | --- | --- |
| `always` | yes | yes | writes block until fsync completes |
| `everysec` (default) | yes | up to 1s of writes lost | negligible |
| `no` | yes | lost until the OS flushes | none |

Under `always` a successful `PUT`/`DELETE`/clone means the record is on disk;
concurrent writers share one fsync through group commit. The cost is real, and
it is dominated by the storage underneath rather than by simpleconf. The same
`wrk -t4 -c200` SET test, `always` against `everysec`:

| Storage | `always` | `everysec` |
| --- | --- | --- |
| Linux VM volume (the benchmarks) | 189k/s | 661k/s |
| macOS APFS/NVMe, native | 24.6k/s | 186k/s |
| ext4/NVMe, previous machine | 19.5k/s | 237k/s |

A virtual disk makes fsync far cheaper than a physical one, so take the 3.5x
ratio in the first row as the floor and the ~10x in the other two as what to
expect on real hardware.

`everysec` and `no` both survive `kill -9`, because the writer flushes each
batch to the kernel before going idle; they differ only in exposure to power
loss.

When the disk fails, simpleconf does what Redis and PostgreSQL do rather than
undo writes in memory:

- A write to the file fails (a full disk, say): under `always` the server
  exits without answering the writers still waiting, and a restart reloads the
  file, so nothing that was not stored survives. Under `everysec` and `no` it
  cuts the partial record off the file and refuses writes, with HTTP `503` or
  TCP `-ERR`, while reads carry on; it retries every second and accepts writes
  again once the pending records are stored. A vacuum that succeeds also ends
  the refusal.
- An fsync fails: the server exits under `always` and `everysec`. After a
  failed fsync the kernel may already have dropped the unwritten data, so a
  later fsync that succeeds proves nothing.

Run it under a supervisor that restarts it, such as systemd or Docker's
`--restart`. If the disk is still broken, the restart fails too, so the fault
cannot go unnoticed.

A vacuum, and every clean shutdown, rewrites the file as one snapshot. The
snapshot is written to a temporary file and renamed into place, and the
previous file is kept alongside it with a timestamp suffix. `db.backups` sets
how many of these are kept, 3 by default: the oldest go first, `0` keeps none
and `-1` keeps them all.

## Security

By default anyone who can reach a port can read and change the document, over
plain TCP. Three settings change that; each works without the others.

```yaml
auth:
  token: change-me-admin          # may do everything; also AUTH_TOKEN
  tokens:
    - name: web                   # only used in error messages
      token: change-me-web
      read: [product, limits]
      write: [product.flags]
tls:                              # HTTP and TCP
  cert: /etc/simpleconf/cert.pem
  key: /etc/simpleconf/key.pem
node_tls:                         # the Raft and peers ports
  cert: /etc/simpleconf/node.pem
  key: /etc/simpleconf/node-key.pem
  ca: /etc/simpleconf/ca.pem
```

A section that is empty, incomplete or has a key simpleconf does not know
stops the server from starting. A misspelt section name is only warned about,
so check the log line at startup that says which of the three are on. They
need v0.9.0: older versions ignore them and start open.

### Tokens

HTTP clients send `Authorization: Bearer <token>`. TCP clients send
`AUTH <token>` first; until then the server answers only `PING`, and closes
the connection after any other command or after 10 seconds.

```bash
curl -H 'Authorization: Bearer change-me-web' localhost:23456/db/product
```

- `read` and `write` list key paths. Each covers itself and everything below
  it: `product` covers `product.name` but not `products`. A dot inside a key is
  escaped as in any key path, and `"*"` covers the whole document. `write`
  also allows reading.
- Everything not listed is refused. There are no rules that take a permission
  away.
- Two writes reach outside the path they name, as they do without tokens.
  Setting `app.flags.x` when `app` holds a plain value, such as a number,
  replaces that value with an object. Deleting an array element moves the ones
  after it down, so a rule such as `list.0` then covers a different element.
  Give rules paths made of object keys.
- Reading or watching the whole document needs `read: ["*"]`; a vacuum needs
  `write: ["*"]`. A clone needs to read its source and write its target.
- A [query](#key-paths) is allowed if the plain keys it starts with are:
  `product.*.id` needs `product`, and `*.id` needs `"*"`.
- `GET /` and `GET /ready` need no token, so that health checks can use them.

Tokens are stored as written in `configs/config.yml`; make the file readable
by the server alone. They are read at startup, so changing one takes a
restart. In a cluster each node checks its own clients, so give every node the
same `auth` section.

### TLS

`tls` applies to the HTTP and TCP ports alike, which then refuse plain
connections. The certificate files are read again when they change, so
renewing them does not take a restart. Without `tls`, tokens cross the network
in the clear. In a Raft cluster, write `raft.http_addr` and the HTTP addresses
in `raft.peers` with `https://`.

### Between nodes

Tokens do not protect the Raft and peers ports: whoever can reach one can read
and write the whole document. Keep these ports on a private network, or set
`node_tls`, with which nodes only talk to nodes that hold a certificate signed
by `ca`. Host names in the certificates are not checked, so use a CA that signs
nothing else. All nodes must have it or none, so turning it on means stopping
the whole cluster. The node certificates are read again when they change; `ca`
is not.

### Post-quantum cryptography

Someone who records encrypted traffic today may be able to read it once large
quantum computers exist. A key exchange that includes ML-KEM guards against
that:

| Connection | Key exchange |
| --- | --- |
| `tls`, client supports `X25519MLKEM768` | X25519 combined with ML-KEM-768 |
| `tls`, any other client, including all on TLS 1.2 | classical only |
| `node_tls` | always X25519 combined with ML-KEM-768 |
| no TLS | none: the traffic is readable now |

v0.9.0 prefers the same exchange between nodes but does not insist on it.

Certificates still use classical signatures such as ECDSA. Forging one takes a
quantum computer at the time of the connection, so recorded traffic is not at
risk from that.

### Making node certificates

To make a CA and a certificate for `node1`:

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -keyout ca-key.pem -out ca.pem -days 3650 -subj "/CN=simpleconf nodes"
openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -keyout node1-key.pem -out node1.csr -subj "/CN=node1"
openssl x509 -req -in node1.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial \
  -days 365 -out node1.pem
```

## Raft cluster

Each node needs its own `raft.node_id`, `raft.listen` and data directory, and
every node lists all of them in `raft.peers` as `id,raft_addr,http_addr`; the
HTTP address is optional. Set
`raft.bootstrap: true` on one node, for the first start of the cluster only.
Three nodes on 10.0.0.1–3, as configured on the first:

```yaml
db:
  dir: /var/lib/simpleconf
listen: :23456
raft:
  enabled: true
  node_id: node-1
  listen: 10.0.0.1:7001               # an address the other nodes can reach, not 0.0.0.0
  http_addr: http://10.0.0.1:23456    # told to clients as the leader's address
  bootstrap: true
  fsync: always                       # or everysec; see below
  peers:
    - node-1,10.0.0.1:7001,http://10.0.0.1:23456
    - node-2,10.0.0.2:7001,http://10.0.0.2:23456
    - node-3,10.0.0.3:7001,http://10.0.0.3:23456
```

The addresses can be hostnames, as long as every node can resolve and reach
them. Three nodes in Docker Compose:

```yaml
# compose.yaml
services:
  node1:
    image: shonhen/simpleconf
    hostname: node1
    ports: ["23451:23456"]
    volumes: ["./node1.yml:/configs/config.yml:ro", "node1:/data"]
  node2:
    image: shonhen/simpleconf
    hostname: node2
    ports: ["23452:23456"]
    volumes: ["./node2.yml:/configs/config.yml:ro", "node2:/data"]
  node3:
    image: shonhen/simpleconf
    hostname: node3
    ports: ["23453:23456"]
    volumes: ["./node3.yml:/configs/config.yml:ro", "node3:/data"]

volumes:
  node1:
  node2:
  node3:
```

```yaml
# node1.yml
db:
  dir: /data
listen: :23456
raft:
  enabled: true
  node_id: node1
  listen: node1:7001
  http_addr: http://node1:23456
  bootstrap: true
  peers:
    - node1,node1:7001,http://node1:23456
    - node2,node2:7001,http://node2:23456
    - node3,node3:7001,http://node3:23456
```

`node2.yml` and `node3.yml` are the same with their own `node_id`, `listen`
and `http_addr`, and without `bootstrap`. After `docker compose up -d`, a write
to any node reaches all three; followers apply it a moment after
the reply:

```bash
curl -X PUT localhost:23452/db/app.name -d '"demo"'
sleep 1
curl localhost:23453/db/app          # {"name":"demo"}
```

Writes are committed through the leader. Nodes talk to each other only over
the Raft port: a follower passes a write on to the leader there, and the HTTP
and TCP ports are for clients. With `raft.forward: false` a follower refuses
the write instead and names the leader's `http_addr`. Reads are answered by the node that
receives them, so a follower can briefly return a value the leader has already
replaced.

A node that has just started does not have its data until it has heard from a
leader and applied the log. Until then it answers reads and watches with `503`,
or `-ERR not ready` over TCP, so that a stored key is not taken for a deleted
one. That usually takes about a second or less, and several seconds for a node
that missed many writes. While a majority of the nodes is down there is no
leader, and it lasts until there is one.

`GET /ready` returns `200` once reads are answered and `503` before. Use it to
decide whether to send a node traffic. `GET /` returns `200` as soon as the
process is up; use that one to decide whether to restart it. A node that loses
the leader later stays ready and answers from the data it has.

With Raft enabled the append-only file is not used, and `db.fsync` does not
apply: the Raft log and its snapshots, under `db.dir/raft`, hold the data.
`raft.fsync` decides when a node's log entries reach its disk:

| `raft.fsync` | A write is acknowledged once | It can still be lost if |
| --- | --- | --- |
| `always` (default) | a majority of nodes have fsynced it | a majority of the disks fail |
| `everysec` | a majority of nodes have it; each fsyncs within a second | a majority lose power in the same second, or a follower that had it loses power and the leader fails before the write reaches another node |

Under both settings a node fsyncs its term and vote every time they change:
a node that forgot its vote could vote twice in one term and let two leaders
be elected. Choose `everysec` only when the nodes do not share a power supply.

Concurrent writes share an fsync, so under `always` a single client writing
one key at a time sees the full cost of the disk. On one test machine a single
writer took about 600 µs per write under `always` and 31 µs under `everysec`; see
[docs/benchmarks.md](docs/benchmarks.md#raft).

## Peers mode

Without Raft, nodes can also copy each other's writes. This is simpler and
weaker than Raft, and is kept for existing deployments.

```yaml
peers:
  listen: :23457                        # accepts writes from other nodes
  addresses:                            # the other nodes' peers.listen
    - 10.0.0.2:23457
    - 10.0.0.3:23457
```

Addresses may also be written `http://10.0.0.2:23457`, as configs from before
v0.8 do.

- On start, a node with an empty document, such as a new node or one whose
  data directory was replaced, copies the document from the first peer that
  answers. A node that already has data keeps it, and gets what it missed
  while it was down from the other nodes' queues. If a queue was lost, for
  example in a crash under `db.fsync: everysec`, the nodes stay different:
  stop the node that is behind, delete its `db.dir`, and start it again to
  copy the whole document.
- Before v0.9.1, a node could also miss writes that reached it while it was
  shutting down. Upgrading does not bring them back: compare `GET /db` across
  the nodes, and write the keys that differ again.
- Each write is queued under `db.dir/peers-wal` before the client gets its
  reply, and sent to every peer in the background, in order. The queue is
  fsynced as `db.fsync` says, like the local data. A peer that cannot be
  reached is retried until it comes back. Its queue has no limit, so while it
  is down every write adds its path and body to the queue, on disk and in
  memory. A write a peer rejects as invalid is dropped.
- Nodes send each other queued writes over their own protocol on the peers
  port, up to 256 in one round trip. Nodes from v0.7 or earlier only speak
  HTTP there and cannot exchange writes with this version: upgrade every node
  to v0.8 first. Writes stay queued until the peer can take them.
- Nothing resolves conflicts. Two nodes that change the same key at about the
  same time can end up with different values.

## License

[MIT](LICENSE)
