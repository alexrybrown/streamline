# Story 4.4: Wire Stream Manager to Pipeline — Implementation Plan

> **For Claude:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Connect the stream manager to the source + encoder pipeline so that `StartStream` launches video flow end-to-end and `StopStream` tears it down cleanly.

**Architecture:** A `Pipeline` type in `internal/manager` orchestrates per-stream goroutines (source + encoder worker) with independent cancellation. The stream manager service delegates to this pipeline on start/stop. On stop, the manager publishes a `StreamStateChanged` Kafka event; the packager consumes this event and calls its own `ResetStream` to clear dedup/manifest state.

**Tech Stack:** Go, ConnectRPC, franz-go (Kafka), source package, encoder package, packager package

---

## Progress

| Task | Status | Commit | Notes |
|------|--------|--------|-------|
| 1. Pipeline interface & test doubles | DONE | d32fa23 | `pipeline` interface, `Pipeline` export, `fakePipeline` |
| 2. Service uses Pipeline | DONE | d32fa23 | Pipeline field on ServiceConfig, StartStream→ACTIVE, StopStream→Stop |
| 3. LocalPipeline orchestrator | DONE | d32fa23 | Factory injection, ordered shutdown, goleak, sentinel-based TOCTOU fix |
| 4. StreamStateChanged Kafka events | DONE | d32fa23 | `publisher` interface, `publishStateChanged` helper, nil-safe |
| 5. Packager ResetConsumer | DONE | 8ddbc5f | `messageReader`/`streamResetter` interfaces, 4 table-driven tests |
| 6. Wire ResetConsumer in cmd/packager | DONE | 746d416 | `resetConsumerGroupID` constant, goroutine before HTTP server |
| 7. Wire LocalPipeline in cmd/stream-manager | DONE | d32fa23 | Config fields, NewLocalPipeline, adapters, Kafka producer |
| 8. End-to-end verification | **TODO** | — | See checklist below |

### Uncommitted Work

**`internal/manager/pipeline.go`** has uncommitted reviewer fixes:
1. **Temp directory cleanup on Stop** — `runningPipeline.tempDir` tracked, `os.RemoveAll` in `Stop`
2. **TOCTOU race fix** — sentinel entry in map during factory creation prevents concurrent `Start` for same streamID from leaking goroutines
3. **Temp dir creation moved to `Start`** — `encoderConfig.OutputDir` field added, `NewLocalPipeline`'s encoder factory uses `ec.OutputDir` instead of creating its own temp dir

These changes need to be committed before proceeding to Task 8.

### Worktree

- **Path:** `.worktrees/story-4.4`
- **Branch:** `story/4.4-wire-pipeline`
- **Base:** `5690ff5` (main)

---

## Implementation Notes (deviations from original plan)

1. **`runningPipeline` uses separate `encoderDone`/`sourceDone` channels** instead of a single `done` channel. This enables correct ordered shutdown (wait for encoder, then cancel source, wait for source).

2. **`fakePipeline` lives in `service_test.go`** (not `pipeline_test.go`) since it's only used by service tests.

3. **Sentinel-based duplicate stream guard** in `Start` — inserts nil placeholder in map before factory creation, cleans up on failure via deferred function.

4. **`NewLocalPipeline` (exported) wraps `newLocalPipeline` (unexported)** — public config has only data fields, unexported config adds factory injection for testing.

5. **Adapters**: `sourceAdapter` bridges `source.Source.Start()` → `runnable.Run()`. `encoderAdapter` wraps `encoder.Worker.Run()` and calls `Close()` to release Kafka resources.

6. **Named constants added**: `defaultAudioCodec`, `tempDirPrefix`, `resetConsumerGroupID`, `goroutineStartTimeout`, `goroutineStartPoll`.

---

## Task 8: End-to-End Verification

### Prerequisites
- Commit the uncommitted reviewer fixes to `pipeline.go`
- Run `goimports -local github.com/alexrybrown/streamline -w cmd/ internal/`

### Step 1: Start infrastructure

```bash
cd deployments/docker && docker compose up -d
```

### Step 2: Start packager and stream manager

```bash
go run ./cmd/packager &
go run ./cmd/stream-manager &
```

### Step 3: Start a stream

```bash
buf curl --data '{"source_uri":"bbb","encoding_profile":{"codec":"libx264","width":1920,"height":1080,"bitrate_kbps":4000,"framerate":30,"segment_duration_s":6}}' \
  http://localhost:8080/streamline.v1.StreamManagerService/StartStream
```

Verify: returns stream with ACTIVE state and a stream ID.

### Step 4: Verify HLS output

```bash
# Wait ~15s for segments to accumulate
curl http://localhost:8082/hls/<streamID>/stream.m3u8
```

Verify: returns valid M3U8 playlist with segment entries.

### Step 5: Verify browser playback

Open `web/verify.html` and point it to `http://localhost:8082/hls/<streamID>/stream.m3u8`.

### Step 6: Stop the stream

```bash
buf curl --data '{"stream_id":"<streamID>"}' \
  http://localhost:8080/streamline.v1.StreamManagerService/StopStream
```

Verify: returns stream with STOPPED state. Source and encoder processes exit. Packager logs "stream state reset".

### Step 7: Run full test suite

```bash
go test ./... -race -timeout 120s
```

Expected: all pass, no regressions.

### Step 8: Commit and update progress tracker

```
feat(manager): wire stream manager to source + encoder pipeline (Story 4.4)
```

Update `docs/plans/00-overview.md` progress tracker: Story 4.4 done.

---

## Verification Checklist (before merge)

- [ ] Uncommitted `pipeline.go` reviewer fixes committed
- [ ] `goimports` formatting applied
- [ ] `go test ./internal/manager/... -race` passes
- [ ] `go test ./internal/packager/... -race` passes
- [ ] `go test ./... -race` passes (full suite, no regressions)
- [ ] `buf curl StartStream` creates stream in MongoDB, starts encoder + source
- [ ] `curl http://localhost:8082/hls/<streamID>/stream.m3u8` returns valid M3U8
- [ ] `web/verify.html` plays video
- [ ] `buf curl StopStream` stops encoder + source, resets packager state
- [ ] Coverage >= 90% on `internal/manager`
- [ ] `goleak.VerifyNone` on all async tests
