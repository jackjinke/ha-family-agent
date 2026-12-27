#include <cassert>
#include <cstdio>

#include "../components/wake_audio_upload/snapshot_queue.h"

using esphome::wake_audio_upload::SnapshotQueue;
using esphome::wake_audio_upload::WakeSnapshotMeta;

namespace {

WakeSnapshotMeta make_meta(const char *kind, uint32_t seq) {
  WakeSnapshotMeta m{};
  m.trigger_kind = kind;
  m.trigger_seq = seq;
  return m;
}

}  // namespace

int main() {
  // 1. Core regression: near_miss is actively uploading when a real wake fires.
  //    The wake must freeze into the second slot (not be dropped) and wait until
  //    Assist finishes and calls request_flush().
  {
    SnapshotQueue q(2);
    const int nm_slot = q.acquire_freeze_slot(false);
    assert(nm_slot == 0);
    q.commit_freeze(nm_slot, 304000, make_meta("near_miss", 46));
    assert(q.request_flush(false) == 0);
    assert(q.active_slot() == 0 && q.pending_slot() == -1);

    // User immediately calls again and wakes while near_miss #46 is uploading.
    q.on_wake_started();
    const int wake_slot = q.acquire_freeze_slot(true);
    assert(wake_slot == 1);
    q.commit_freeze(wake_slot, 215000, make_meta("wake", 47));
    assert(q.pending_slot() == 1);

    // Case 1a: near_miss finishes while Assist turn is STILL active -> must NOT
    // upload wake #47 prematurely during playback/listening.
    assert(q.finish_active_and_next(false) == -1);
    assert(q.active_slot() == -1 && q.pending_slot() == 1);

    // Assist returns to idle -> flush immediately dispatches wake #47.
    assert(q.request_flush(false) == 1);
    assert(q.slot(1).meta.trigger_seq == 47 && q.slot(1).meta.is_wake());
    assert(q.finish_active_and_next(false) == -1);
    assert(q.active_slot() == -1 && q.pending_slot() == -1);
  }

  // 2. Deferred flush: Assist finishes and calls request_flush() while near_miss
  //    upload is still in flight -> worker immediately chains wake upload next.
  {
    SnapshotQueue q(2);
    const int nm_slot = q.acquire_freeze_slot(false);
    q.commit_freeze(nm_slot, 304000, make_meta("near_miss", 8));
    assert(q.request_flush(false) == 0);

    q.on_wake_started();
    const int wake_slot = q.acquire_freeze_slot(true);
    assert(wake_slot == 1);
    q.commit_freeze(wake_slot, 646400, make_meta("wake", 9));

    // Assist finishes before HTTP upload of #8 completes.
    assert(q.request_flush(false) == -1);
    assert(q.flush_pending());

    // Worker finishes #8 and immediately receives #9.
    assert(q.finish_active_and_next(false) == 1);
    assert(q.active_slot() == 1 && q.slot(1).meta.trigger_seq == 9);
    assert(q.finish_active_and_next(false) == -1);
  }

  // 3. Priority invariant: a near_miss must never overwrite a queued wake,
  //    while a wake supersedes an unstarted near_miss and cancels deferred flush.
  {
    SnapshotQueue q(2);
    const int w1 = q.acquire_freeze_slot(true);
    assert(w1 == 0);
    q.commit_freeze(w1, 646400, make_meta("wake", 10));
    assert(q.acquire_freeze_slot(false) == -1);  // near_miss blocked by pending wake
    assert(q.pending_slot() == 0 && q.slot(0).meta.trigger_seq == 10);

    // Upload wake #10, stage near_miss #11, request flush, then wake #12 arrives.
    assert(q.request_flush(false) == 0);
    const int nm = q.acquire_freeze_slot(false);
    assert(nm == 1);
    q.commit_freeze(nm, 304000, make_meta("near_miss", 11));
    assert(q.request_flush(false) == -1);
    assert(q.flush_pending());

    // Wake #12 starts -> clears flush_pending and overwrites staged near_miss #11.
    q.on_wake_started();
    assert(!q.flush_pending());
    const int w2 = q.acquire_freeze_slot(true);
    assert(w2 == 1);
    q.commit_freeze(w2, 200000, make_meta("wake", 12));
    assert(q.finish_active_and_next(false) == -1);  // waits for Assist idle
    assert(q.request_flush(false) == 1);
    assert(q.slot(1).meta.trigger_seq == 12);
    assert(q.finish_active_and_next(false) == -1);
  }

  // 4. Privacy discard: mute/suspend advances epoch and clears staged snapshot.
  {
    SnapshotQueue q(2);
    const int s0 = q.acquire_freeze_slot(false);
    q.commit_freeze(s0, 304000, make_meta("near_miss", 20));
    assert(q.request_flush(false) == 0);
    const uint32_t e0 = q.slot(0).epoch;

    const int s1 = q.acquire_freeze_slot(true);
    q.commit_freeze(s1, 646400, make_meta("wake", 21));
    assert(q.request_flush(false) == -1);

    const uint32_t e1 = q.discard();
    assert(e1 != e0);
    assert(q.pending_slot() == -1 && !q.flush_pending());
    assert(q.finish_active_and_next(true) == -1);
  }

  // 5. Graceful single-slot fallback when PSRAM only fits one snapshot buffer.
  {
    SnapshotQueue q(1);
    const int s0 = q.acquire_freeze_slot(false);
    assert(s0 == 0);
    q.commit_freeze(s0, 304000, make_meta("near_miss", 30));
    assert(q.request_flush(false) == 0);
    assert(q.acquire_freeze_slot(true) == -1);
    assert(q.finish_active_and_next(false) == -1);
    assert(q.acquire_freeze_slot(true) == 0);
  }

  std::printf("Wake audio upload two-slot queue tests passed\n");
}
