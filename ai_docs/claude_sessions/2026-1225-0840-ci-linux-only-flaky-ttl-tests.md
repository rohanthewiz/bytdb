# Session: CI on Linux only, and btypedb's flaky TTL tests

- **Session ID:** `566532b3-8833-495d-b4f1-4e51dd4f4445`
- **Date:** 2026-12-24 to 2026-12-25
- **Continues:** `2026-1224-1613-release-v0.28.0` (same session; that doc covers the
  release and N-188)
- **Asked:** fix the flaky `TestLiveLen`; then, after asking when CI runs, cut what it
  runs, and in the end drop macOS from it

## What changed

| Change | btypedb | bytdb |
|---|---|---|
| `TestLiveLen` and `TestTTLExpiryHidesKey` on a fake clock (N-188) | `5b38b04` | |
| Pushes that only change `ai_docs/` or `.claude/` start no run; macOS off pushes | `e6de99f` | `60f4a47` |
| macOS out of CI altogether | `eac8943` | `fb76598` |
| checkout v7, setup-go v7, upload-artifact v7 (N-191) | `510bdb6` | `441170b` |

No product code changed after `v0.28.0`. btypedb stays at `v0.12.1`.

## CI now

- **Pushes to `main` and pull requests:** everything but fuzzing, on Linux.
- **Nightly:** fuzzing only.
- **By hand** (`gh workflow run ci.yml --ref main`): everything, fuzzing included.
- **Tags start nothing**, and never did. What protects a release is the run on `main`
  before it.

## Decisions

- **CI was not cut down to releases only.** A published Go version can't be taken back,
  so a problem has to show before the tag, and a run per push shows which commit broke
  something. Both repos are public, so the runs cost nothing.
- **macOS went in two steps.** First it was kept for pull requests and manual runs. Then
  the next bytdb run lost its macOS job twice more, and the user dropped it for now:
  local testing on a Mac is enough (N-190 is to bring it back).
- **The release steps took over what that job did.** They asked for a plain `go test`,
  and now ask for CI's own commands on a Mac: `-race`, and every benchmark once,
  against the btypedb that `go.mod` pins.
- `docs/` is not on the skip list, because the book job checks its pages.

## Evidence

- `TestLiveLen` failed 27 of 48 runs with eight copies side by side, and 0 of 3,200
  after the fix. The other test's details are in the release doc.
- On this Mac, against the published btypedb `v0.12.1`: vet and `-race` on every package
  of the root and pgwire modules, and all 213 benchmarks once. All passed.
- btypedb's macOS job did get a machine once, on `e6de99f`, and passed. bytdb's last
  macOS pass in CI is `a0fe03c`; the Go code has not changed since.
- A manual run on `60f4a47` passed all ten fuzz targets.
- Both repos are green on the Linux-only setup.
- The new action versions ran every job on a temporary branch, with one fuzz job in each
  repo failing on purpose. The upload step only runs when fuzzing finds something, so a
  green run says nothing about it. Both uploads were downloaded and checked.

## For the next session

- **A cancelled job with no steps is not a failure.** GitHub had no runner for it. The
  run is still marked as failed, so look at the job's `steps` before the conclusion.
- **Runs on one branch share a concurrency group.** A push cancels the run before it, a
  manual one included, unless it only changes the skipped folders.
- `gh run watch` gave up early once while the job was still queued. A loop on
  `gh run view --json status` survives that.
- **CI no longer downloads a newer Go by itself.** setup-go sets `GOTOOLCHAIN=local`, so
  a tool that needs more than the Go in `go.mod`, a newer `staticcheck` say, fails there.
- **`testing/synctest` suits tests that need a key live at one check and expired at the
  next**: time stands still during file I/O.

## Next

Closed: N-191. Declined: None. Raised: N-190, N-191. Deferred: N-190. Promoted: None.
Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.
