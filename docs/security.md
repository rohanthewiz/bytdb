# Encryption & Security

Two independent layers: **encryption at rest** (the storage log becomes
AES-256-GCM ciphertext) and **wire security** (TLS plus SCRAM-SHA-256
authentication with channel binding). Either works without the other.

## Encryption at rest

Open with a 32-byte key and the on-disk log becomes ciphertext, while rows stay
plaintext in memory — the in-memory B-tree orders by the decoded key, so
queries, ordering, and range scans pay no crypto cost:

```go
key := loadKey() // 32 bytes from env / file / your KMS; bytdb never sources or persists it
e, err := bytdb.Open("app.db", bytdb.WithEncryptionKey(key))
```

### What exactly is encrypted

The scope is **value-only**: each record's *value* is sealed; the tuple-encoded
key, the record framing, and the CRC stay cleartext.

```mermaid
flowchart TD
    subgraph rec ["one WAL record on disk (encrypted database)"]
        direction LR
        op["op<br/>(1 B)"] --> kl["klen<br/>(4 B)"] --> vl["vlen<br/>(4 B)"] --> k["key bytes<br/>— cleartext —"] --> v["nonce (12 B) ‖ AES-256-GCM(value)<br/>— ciphertext —"] --> crc["crc32<br/>(4 B)"]
    end
    aad["AAD = op ‖ key bytes<br/>(a record moved to another key or op fails to open)"] -.-> v
```

Consequences of that scope:

- **Torn-tail detection and crash recovery run before any key is needed** —
  the `op|klen|vlen|…|crc32` framing is outside the ciphertext, so replay
  finds the end of the valid log exactly as in a plaintext file, and the CRC
  still catches bit-rot. A decrypt failure *past* a valid CRC is a hard error,
  never mistaken for a torn tail.
- **Primary-key column values are not protected.** The design targets
  databases whose PKs are surrogate IDs/UUIDs. TTL deadlines *are* hidden
  (they are sealed inside the value).
- This protects data at rest — a stolen disk, backup, or object-store
  replica — not a running process's memory.

Each record gets a fresh random 12-byte nonce from `crypto/rand`, stored
inline as the value prefix. Delete records carry no value and are not sealed.

### Keys, header, and fail-fast opens

The 32-byte master key is never used directly: HKDF-SHA256 derives two
subkeys — one for record sealing, one for a header **key-check value** (KCV)
that makes a wrong key fail before any record is read.

```mermaid
flowchart TD
    master["master key (32 B, caller-supplied)"] --> hkdf[HKDF-SHA256]
    hkdf --> reckey["record subkey<br/>info: btypedb/wal/record/v2"]
    hkdf --> kcvkey["KCV subkey<br/>info: btypedb/wal/kcv/v2"]
    reckey --> seal["per-record AES-256-GCM<br/>fresh random nonce each"]
    kcvkey --> kcv["header KCV: seal a constant<br/>(deterministic — the 44-byte header<br/>is a key-time constant)"]
```

Encrypted logs carry a v2 header (44 bytes: magic, version, CRC, cipher
flags, KCV) whose 16-byte prefix is byte-identical in shape to the plaintext
v1 header — so an older, encryption-unaware binary rejects the file cleanly
with a format-version error rather than misreading it.

`Open` reconciles key vs file before reading a single record:

```mermaid
flowchart TD
    open([Open with / without key]) --> hdr{file header}
    hdr -- "v1 plaintext, key supplied" --> ne([ErrNotEncrypted])
    hdr -- "v2 encrypted, no key" --> kr([ErrKeyRequired])
    hdr -- "version > 2" --> nf([ErrNewerFormat])
    hdr -- "v2, key supplied" --> flags{cipher/scope<br/>flags match?}
    flags -- no --> cm([ErrCipherMismatch])
    flags -- yes --> kcv{KCV verifies<br/>under this key?}
    kcv -- no --> wk([ErrWrongKey])
    kcv -- yes --> replay[replay records,<br/>decrypting each value] --> ready([ready])
```

There is **no in-place conversion or online key rotation** yet — migrate (or
rotate) by copying rows into a fresh database opened with the new option.
Compaction re-seals every live record with a fresh nonce and writes a fresh
(byte-identical) header, and splices the recent tail as raw already-sealed
bytes — the encrypted log compacts exactly like a plaintext one.

### Encryption × replication and backup

`Backup`/`BackupTo` and the `replicate` package all ship **raw log bytes**, so
their output is ciphertext automatically — no plaintext ever reaches a bucket
(`replicate/encrypt_replication_test.go` asserts this). A follower or a
`Restore` target needs the **same key** to `Open` and serve. **Lose the key
and the data — and every backup — is unrecoverable.**

### Giving bytdbd the key

`bytdbd` takes the key out-of-band, never on the command line (which would
leak through `ps` and shell history):

```sh
bytdbd -db app.db -encryption-key-file /etc/bytdb/app.key   # or
bytdbd -db app.db -encryption-key-env  BYTDB_KEY
```

The key material may be 32 raw bytes, 64 hex characters, or base64 of 32
bytes. The two flags are mutually exclusive.

## Wire security

### TLS

Set `Server.TLSConfig` (or `bytdbd -tls-cert/-tls-key`) and the server accepts
the Postgres `SSLRequest` upgrade; `Server.RequireTLS` / `-require-tls`
refuses plaintext sessions (SQLSTATE 28000). Two details worth knowing:

- Any bytes a client pipelines *before* the TLS upgrade are rejected
  outright — the plaintext-injection defense.
- `bytdbd` forces TLS ≥ 1.2. GSS encryption requests are declined cleanly.

A 30-second startup timeout bounds the whole handshake (startup + TLS +
authentication), the analogue of Postgres's `authentication_timeout`.

### SCRAM-SHA-256 authentication

Auth is **trust** by default (user/database accepted and ignored — bind to
loopback or a trusted network). With a credentials registry set, RFC 5802
SCRAM-SHA-256 runs for real, and SCRAM-SHA-256-PLUS (channel binding) is
offered when the session is on TLS with an unambiguous server certificate:

```go
creds := pgwire.NewCredentials()
creds.SetPassword("app", "s3cret")                  // hashed immediately; password not retained
creds.SetVerifier("ro", verifierFromPostgres)       // accepts pg_authid-format verifiers verbatim
srv := pgwire.NewServer(db)
srv.Auth = creds
```

Stored credentials use Postgres's own verifier format
(`SCRAM-SHA-256$4096:<salt>$<StoredKey>:<ServerKey>`), so verifiers exported
from a real Postgres `pg_authid` drop in unchanged. Passwords are SASLprep'd
and run through PBKDF2-HMAC-SHA256 (4096 iterations); only the verifier is
ever stored.

```mermaid
sequenceDiagram
    participant C as client (psql / pgx)
    participant S as pgwire
    C->>S: StartupMessage(user)
    S-->>C: AuthenticationSASL — mechanisms:<br/>[SCRAM-SHA-256-PLUS,] SCRAM-SHA-256
    C->>S: SASLInitialResponse<br/>gs2 header + "n=*,r=⟨client-nonce⟩"
    Note over S: validate gs2 flag against what was offered<br/>("y" + PLUS offered ⇒ downgrade detected)
    S-->>C: AuthenticationSASLContinue<br/>"r=⟨client+server nonce⟩,s=⟨salt⟩,i=4096"
    C->>S: SASLResponse<br/>"c=⟨binding⟩,r=⟨nonce⟩,p=⟨client proof⟩"
    Note over S: recompute ClientKey from proof,<br/>constant-time compare SHA256(ClientKey) vs StoredKey
    S-->>C: AuthenticationSASLFinal "v=⟨server signature⟩"
    S-->>C: AuthenticationOk · BackendKeyData · ReadyForQuery
    Note over C,S: any failure → uniform 28P01<br/>"password authentication failed" — never names the step
```

Hardening details, all tested (`pgwire/auth_tls_test.go`):

- **Channel binding** is `tls-server-end-point` (RFC 5929): the client's
  `c=` value must embed the SHA-256 hash of the served certificate and is
  covered by the proof, so a relayed/MITM'd handshake fails. A client that
  says "I support binding but chose not to" (`y,`) while the server offered
  PLUS trips the RFC 5802 **downgrade detection**.
- **Unknown users are indistinguishable from wrong passwords**: the server
  synthesizes a deterministic mock verifier for unknown users and folds the
  "user exists" bit in only after the constant-time proof comparison.
- Every failure path returns the same FATAL 28P01 message.

### Query cancellation and timeouts

Out-of-band cancellation works as in Postgres: the server issues real
`BackendKeyData` (crypto-random secrets), and a `CancelRequest` on a fresh
connection — accepted before auth, by design, since the issuing session is
blocked — cancels the matching backend if pid *and* secret match, silently
otherwise (so cancellation can't probe live PIDs). A cancelled statement
returns SQLSTATE 57014 and the connection survives.

The timeout lineup:

| Timeout | Default | Effect |
|---|---|---|
| `SET statement_timeout` | 0 (off) | Bounds every statement, including its wait for the writer lock behind another session's open block; 57014 on expiry, and a write that gave up waiting never runs — a runaway query no longer wedges the global writer lock |
| Idle-in-transaction | **5 min, on by default** | FATAL 25P03; deliberately non-Postgres default, because a writable block holds bytdb's single writer lock |
| Idle session | off | FATAL 57P05 when enabled |
| Startup (incl. TLS + SCRAM) | 30 s | Connection dropped |
| I/O read | 60 s | Bounds reading one message body once it has started arriving; connection dropped |
| I/O write | 60 s | Bounds a *stall*: re-armed before every socket write, so a client reading a large result slowly but steadily is never cut off, and time spent executing (waiting for the writer lock, say) never counts against it; connection dropped |
| Max connections | 100 | FATAL 53300 "sorry, too many clients already"; cancel connections are exempt. Past twice the cap, new connections are closed at once, before any handshake, so a connect flood cannot exhaust file descriptors |

Each connection also has resource ceilings (16 K prepared statements/portals,
bounded message-body preallocation) and a per-connection panic fence that
returns XX000 instead of killing the process.

## bytdbd flag reference

| Flag | Default | Meaning |
|---|---|---|
| `-db` | *(required)* | Database file, created if absent |
| `-addr` | `127.0.0.1:5433` | TCP listen address; empty disables TCP (then `-socket` is required) |
| `-socket` | — | Also listen on a Unix-domain socket in this directory, named `.s.PGSQL.<port>` with `-addr`'s port (5433 without TCP), so `psql -h <dir>` and pgx `host=<dir>` find it. Mode 0777 like Postgres's default: who may connect is `-auth-file`'s and the directory's call. A stale socket file is replaced; a live one is an error. Exempt from `-require-tls`, as Postgres's `local` lines are |
| `-auth-file` | *(trust)* | `user:password` or `user:SCRAM-SHA-256$...` per line; `#` comments |
| `-tls-cert` / `-tls-key` | — | PEM pair; enables the `SSLRequest` upgrade |
| `-require-tls` | false | Refuse non-TLS sessions (TCP only; see `-socket`) |
| `-encryption-key-file` / `-encryption-key-env` | — | WAL encryption key (32 raw bytes, 64 hex, or base64) |
| `-sync` | `always` | WAL fsync policy: `always` or `never` |
| `-idle-tx-timeout` | `0` (= 5 min) | Negative disables |
| `-idle-timeout` | `0` (off) | Close a session idle *between* statements this long (FATAL 57P05); a slowloris backstop for untrusted clients |
| `-write-timeout` / `-read-timeout` | `0` (= 60 s) | Max time blocked writing one statement's output to a client that stopped reading / reading one message body once started; negative disables |
| `-concurrent-writes` | false | Optimistic concurrent write transactions (snapshot isolation, 40001 on conflict) — see [Concurrency](concurrency.md) |
| `-compact-min-bytes` / `-compact-growth-pct` | `0` (= 32 MB / 100%) | Auto-compaction thresholds; a negative `-compact-min-bytes` disables auto-compaction |
| `-max-conns` | `0` (= 100) | Connection cap |
| `-max-result-rows` | `1000000` | Rows one query may hold in memory; `0` disables (54000 when exceeded). A tenth of the embedded engine's 10M default: the server materializes each client's whole result before sending it, so this bounds memory per connection |
| `-max-txn-writes` | `10000000` | Row inserts and updates one transaction may stage; `0` disables (54000 when exceeded) |
| `-memory-ceiling` | `auto` | Refuse inserts, updates and large results past this live heap: `auto` (90% of `GOMEMLIMIT`), `off`, or a size like `6GiB` (53200 when exceeded). Separately, the server does not start if loading the database takes it past `GOMEMLIMIT` itself |
| `-log-queries` | false | Log SQL, duration, and outcome per statement |
| `-shutdown-grace` | `10s` | On SIGTERM/SIGINT: idle sessions end at once (FATAL 57P01); running statements get this long to finish and reply before they are canceled. A second signal stops at once |
| `-metrics-addr` | — | Serve Prometheus `/metrics` (engine, connections, replication) and `/healthz` here; unauthenticated, so bind it privately |
| `-replicate-s3` | — | Ship the log to `s3://bucket/prefix` while serving ([Replication](replication.md#from-bytdbd)); credentials from `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` / `AWS_SESSION_TOKEN` |
| `-restore-from` | — | At startup, if `-db` does not exist, restore it from `s3://bucket/prefix` first; an existing file is never replaced |
| `-replicate-interval` | `5s` | How often the log ships: the replica's data-loss window |
| `-s3-endpoint` / `-s3-region` / `-s3-virtual-host` | AWS regional endpoint / `$AWS_REGION` or `us-east-1` / false | Where the bucket lives, for S3-compatible stores (MinIO, Linode, R2, ...) |

Configuration is validated before the database opens, so a bad flag can never
strand a half-open engine.

**SIGHUP** re-reads `-auth-file` and the `-tls-cert` / `-tls-key` pair in
place: a password rotation or a certificate renewal takes effect for new
logins and handshakes without dropping a connection (established sessions
keep the credentials and certificate they started with, and SCRAM-PLUS binds
to the certificate each connection was actually served). A file that fails
to load is logged and the running settings stay. Only what was configured at
startup reloads; SIGHUP never turns authentication or TLS on or off.
