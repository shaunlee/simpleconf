# Benchmarks

Measured on an Apple M6 (12 logical cores, 32 GB), macOS 27.

Everything that crosses a socket — both charts and the throughput tables
below — was measured inside a Linux VM on this machine (OrbStack, Debian 12
containers on host networking, data on VM-native volumes), with the client on
the same machine. etcd, Consul and Valkey only run there, and macOS's loopback
stack is several times slower than Linux's, so putting every server *and* every
client in the VM is what keeps the comparison like for like. The in-memory
benchmarks, which touch no socket, are native macOS.

## Compared with similar tools

Single-key throughput against etcd, Consul and Valkey, all run from their
official Docker images on the same machine with host networking.

![HTTP API throughput: simpleconf, Consul, etcd](images/bench-http.svg)

![Native protocol throughput: simpleconf TCP, Valkey RESP](images/bench-native.svg)

Against Valkey the win is narrow and one-sided: simpleconf leads decisively
only on pipelined reads, at 19.4M GET/s against 6.39M. Unpipelined reads are
about even, and on writes Valkey is ahead. The native protocol chart was
measured at v0.10.2, the HTTP chart before it.

The comparison is not like for like, and the HTTP gaps in particular overstate
the difference in implementation:

- simpleconf and Valkey append to a file fsynced once a second; etcd and
  Consul replicate every write through Raft and fsync it before replying.
- etcd is measured through its HTTP/JSON gateway, not its native gRPC API; a
  local `serializable` read is no faster (42.2k/s), so the gateway is the limit.
- Consul runs as a single server with data on disk, not in `-dev` mode.
- Valkey is shown with the better of two settings at each depth: `--io-threads
  4` at depth 1 (571k GET / 499k SET with the default single thread), the
  default at depth 64 (in an earlier run `--io-threads 4` was slower there,
  at 4.44M GET / 2.45M SET). It executes commands on one thread, while simpleconf serves reads in parallel.
- Valkey is driven by `valkey-benchmark --threads 8`, simpleconf by its own Go
  client, so the client overhead differs.

## TCP pipelining

Because the server only flushes before a read that would block, a client that
pipelines commands collects many replies per write syscall. Measured with 50
connections and `db.fsync: everysec`, against a 16-byte document and a 20 KB
one, at v0.10.2, medians of 6 runs:

```text
          16 B document            20 KB document
depth     GET        SET          GET        SET
1          835k/s     727k/s       855k/s     735k/s
8         5.89M/s    1.86M/s      6.54M/s    2.49M/s
64       19.41M/s    1.99M/s     31.63M/s    3.21M/s
```

The larger document is not slower. That it is faster at depth 64 was so in
v0.10.1 too (16.0M and 20.5M GET/s in the same session); why has not been
looked into. The charts use the 16-byte document.

## HTTP

`wrk -t4`, same configuration, with a 16-byte document and a 21.8 KB one,
measured before v0.10.2:

```text
              16 B document                  21.8 KB document
conns    GET       SET       DEL        GET       SET       DEL
10       456k/s    493k/s    506k/s     442k/s    523k/s    530k/s
200      1.02M/s   674k/s    707k/s     1.02M/s   708k/s    732k/s
```

With 200 connections HTTP GET edges past unpipelined TCP, but it stays far
below a pipelined one, and for two reasons: HTTP has no pipelining, and a reply
averages around 105 bytes of status line and headers against 10 bytes for the
TCP `GET` reply `$6\n"mark"\n`.

## In-memory operations

Pure function calls against the in-memory document — no syscalls, no network.

```text
cpu: Apple M6
BenchmarkGet-12      	  26091979	         17.07 ns/op	       0 B/op	       0 allocs/op
BenchmarkSet-12      	  15474906	         32.42 ns/op	      24 B/op	       2 allocs/op
BenchmarkDel-12      	  41914687	         11.31 ns/op	       0 B/op	       0 allocs/op
BenchmarkClone-12    	  14133114	         33.84 ns/op	      16 B/op	       1 allocs/op
```

### Many readers at once

The benchmarks above run on one goroutine. A mutex that readers share still
makes them wait for each other, because each of them changes its reader count.
Since v0.10.2, after 256 reads with no write between them, readers mark
themselves in a slot per processor instead, and the next write turns that off
again. In a Linux
container with 12 cores, medians of 10 runs, alternating; the time per
operation is the time that passed divided by all operations done:

```text
                                         v0.10.1    v0.10.2
one goroutine, reads only                12.5 ns    18.5 ns
12 cores, reads only                     30.2 ns    3.1 ns
12 cores, one write in 100,000           30.8 ns    8.0 ns
12 cores, one write in 10,000            21.3 ns    14.1 ns
12 cores, one write in 1,000             16.1 ns    18.2 ns
12 cores, one write in 100               13.4 ns    15.1 ns
```

A read costs 6 ns more when nothing competes with it, a delete or clone 1 to
3 ns, and writes that come often enough take the gain away. Over a socket, one key, 50 connections (200
for HTTP), client and server in one container, medians of 12 runs:

```text
                                         v0.10.1    v0.10.2
TCP GET, 64 commands pipelined           15.9M/s    19.8M/s
same, next to a write every ms or so     20.4M/s    29.7M/s
same, next to a client that only writes  18.0M/s    24.7M/s
TCP GET                                  823k/s     792k/s
TCP SET, 64 commands pipelined           3.32M/s    3.28M/s
HTTP GET                                 1.08M/s    1.09M/s
```

Compare the columns, not the rows, which were always run in the same order.
The last two rows are within the noise. Unpipelined `GET` came out between 0
and 4% slower in repeated comparisons.

A write has to wait for the readers that are in the document. This is how long
one client's `SET` takes, sent one after another, while 50 connections pipeline
`GET`s as fast as they can; medians of 12 runs:

```text
                    12 cores               2 cores
                    v0.10.1    v0.10.2     v0.10.1    v0.10.2
median              127 µs     104 µs      228 µs     195 µs
99th percentile     1.6 ms     1.3 ms      1.6 ms     1.8 ms
```

## Scaling with document size

The document is held as a tree of ordered objects, arrays and raw scalar
leaves, so a keyed read or write costs O(depth). It does not depend on how
large the document is, nor on where in it the key sits. Whole-document reads
are served from a snapshot that is rebuilt only after a write.

```text
BenchmarkDocSize/60B/Get_first-12   	  27580658	         17.50 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/60B/Get_last-12    	  26788578	         17.47 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/60B/Get_whole-12   	  59171895	         8.364 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/60B/Set_last-12    	  15180445	         32.39 ns/op	      24 B/op	       2 allocs/op
BenchmarkDocSize/600B/Get_last-12   	  25712792	         18.48 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/600B/Set_last-12   	  14391562	         34.04 ns/op	      24 B/op	       2 allocs/op
BenchmarkDocSize/6KB/Get_last-12    	  26781790	         18.50 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/6KB/Set_last-12    	  14746504	         33.36 ns/op	      24 B/op	       2 allocs/op
BenchmarkDocSize/60KB/Get_first-12  	  27260786	         17.73 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/60KB/Get_last-12   	  27755959	         17.66 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/60KB/Get_whole-12  	  60433740	         8.304 ns/op	       0 B/op	       0 allocs/op
BenchmarkDocSize/60KB/Set_last-12   	  14311767	         33.82 ns/op	      24 B/op	       2 allocs/op
```

Two costs still grow with the document: rebuilding the snapshot after a write,
paid on the next whole-document read, and holding the tree, which takes about
ten times the document's own size against roughly two for the single string it
replaced. `go test ./internal/db/ -run TestFootprint -v` reports both:

```text
600B   doc=   576B | tree=  4367B (7.6x doc)  | string+snapshot=  1219B (2.1x doc) | tree/string=3.6x
6KB    doc=  6400B | tree= 66852B (10.4x doc) | string+snapshot= 13123B (2.1x doc) | tree/string=5.1x
60KB   doc= 68280B | tree=677450B (9.9x doc)  | string+snapshot=147539B (2.2x doc) | tree/string=4.6x
```

### Reading objects and arrays

The JSON text of an object or array is built on the first read after a change
to it or to anything below it, and kept for the reads and watches that follow.
v0.10.0 built it for every read and for every watcher. A deleted key leaves an
empty slot that is closed later, together with others, where v0.10.0 moved and
reindexed every key behind it at once. `BenchmarkScale` in a Linux container,
medians of 10 runs, alternating; each key holds a 63-byte object:

```text
                                         10 keys               1000 keys
                                     v0.10.0   v0.10.1     v0.10.0   v0.10.1
read an object                       1.2 µs    12 ns       243 µs    12 ns
read an array                        1.4 µs    13 ns       137 µs    13 ns
write below it, read the object      1.4 µs    0.63 µs     176 µs    38 µs
write, read the whole document       1.6 µs    1.1 µs      131 µs    71 µs
delete the oldest key, add it again  210 ns    131 ns      8.6 µs    164 ns
write, 1000 watchers read the object 1.1 ms    21 µs       51 ms     84 µs
```

Single runs on this VM vary by up to 2x, on both sides. The first read
after a write still costs as much as the object is large. Reading or writing a
single plain value takes the same time as before.

Over a socket the reply has to be copied to the client as well, so less of the
difference is left. 50 connections, client and server in one container, medians
of 3 runs:

```text
                                         v0.10.0    v0.10.1
HTTP, 1000 keys (75 KB)                  19k/s      360k/s
HTTP, 10 keys                            579k/s     716k/s
TCP, 1000 keys (75 KB)                   22k/s      207k/s
TCP, 10 keys                             614k/s     771k/s
TCP, 10 keys, 64 commands pipelined      2.3M/s     12.9M/s
```

The kept text costs memory: its own size for each object or array that clients
read, until the next change to it. Clients that read every level of a deeply
nested document make the server keep one copy per level.

Earlier releases held the document as one JSON string. Reads of an early key
were constant-time, but everything else was proportional to the key's offset:
at 60 KB, reading the last key cost 31 µs and rewriting it 14 µs (measured on
the previous machine, against an implementation that no longer exists). It also
meant inserting an unrelated key near the front of the document slowed down
every key behind it. Both properties are gone.

## TCP protocol

`go test ./internal/tcpapi/ -bench Tcp`. The serial benchmarks use a single connection
with a strict request → response ping-pong, so they measure **round-trip
latency**, not throughput. The `*Parallel` variants use one connection per
goroutine.

```text
cpu: Apple M6 (Linux VM)
BenchmarkTcpGet-12              	  949948	      2540 ns/op	      56 B/op	       6 allocs/op
BenchmarkTcpSet-12              	  931627	      2588 ns/op	      80 B/op	       8 allocs/op
BenchmarkTcpDel-12              	  958932	      2520 ns/op	      32 B/op	       4 allocs/op
BenchmarkTcpClone-12            	  928945	      2587 ns/op	      80 B/op	       8 allocs/op

BenchmarkTcpGetParallel-12      	 1779358	      1322 ns/op	      59 B/op	       6 allocs/op
BenchmarkTcpSetParallel-12      	 1738848	      1353 ns/op	      83 B/op	       8 allocs/op
BenchmarkTcpDelParallel-12      	 1780437	      1341 ns/op	      32 B/op	       4 allocs/op
BenchmarkTcpCloneParallel-12    	 1747497	      1375 ns/op	      81 B/op	       8 allocs/op
```

## Raft

`go test ./internal/cluster/ -bench RaftApply -benchtime 5000x`, a single-node
cluster, in a Linux container on the same machine. Every write is a Raft log
entry. Under `raft.fsync: always` it is fsynced before it is applied, and Raft
stores entries in batches, so concurrent writers share an fsync. Under
`everysec` the fsync happens in the background once a second. Medians of 5
runs, measured at v0.8.0:

```text
          always                   everysec
writers   per write   writes/s     per write   writes/s
1         597 µs      ~1.7k        31 µs       ~32k
12        140 µs      ~7.1k        45 µs       ~22k
64         36 µs      ~27k         18 µs       ~56k
```

With `everysec` the disk is no longer the limit, Raft's own pipeline is, and
twelve writers get less through than one. The runs on this VM disk vary by up
to 2x from its fsync spikes, so take single figures as approximate. On macOS, where Go's `fsync` is
`F_FULLFSYNC`, one writer under `always` takes about 4 ms per write.

The apply channel is buffered (hashicorp/raft's `BatchApplyCh`), so writes that
arrive together reach the leader loop together. Measured against the same code
with it off, 10 runs each, alternating:

```text
                    off         on
1 writer, always    429 µs      427 µs     no difference
64, always          36.2 µs     29.2 µs    -19%
64, everysec        26.2 µs     21.8 µs    -17%
```

A three-node cluster in Docker, written to from the host over TCP with 64
connections, did about 8–9.5k writes/s either way; there the network between
host and containers is the limit.

## Peers mode

How fast one node's queued writes reach one peer: 20,000 to 200,000 small
`PUT`s are queued, and the clock stops when the peer has acknowledged all of
them. The receiving node runs `db.fsync: everysec`, so it does not fsync each
write. v0.7 sends one HTTP request per write and waits for the reply; v0.8
sends up to 256 writes in one round trip. Medians of 3 to 5 runs; the middle
column is how long v0.7 takes per write, one round trip plus handling it:

```text
                                        v0.7 per write   v0.7       v0.8
loopback, Linux container               0.021 ms         ~47k/s     ~200k/s
wired LAN, Mac to a Linux machine       0.19 ms          ~5.4k/s    ~186k/s
same, the Linux machine on Wi-Fi        1.6 ms           ~630/s     ~110k/s
```

v0.7 manages one write per round trip, so it falls with the network's latency;
v0.8 spreads a round trip over a batch and stays near what the sender and the
receiving node can process. Under `db.fsync: always` the receiving node
fsyncs every write, and that, not the protocol, limits both versions.
