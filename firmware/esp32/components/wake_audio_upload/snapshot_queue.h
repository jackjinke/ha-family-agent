#pragma once

#include <cstddef>
#include <cstdint>
#include <string>
#include <utility>

namespace esphome::wake_audio_upload {

struct WakeSnapshotMeta {
  std::string trigger_kind{"wake"};
  std::string phrase;
  float mic_gain_db{0.0f};
  uint8_t cutoff_u8{0};
  uint32_t pre_roll_ms{0};
  uint32_t tail_ms{0};
  uint32_t duration_ms{0};
  uint32_t boot_session{0};
  uint32_t trigger_seq{0};
  uint32_t uptime_ms{0};

  bool is_wake() const { return this->trigger_kind == "wake"; }
};

struct SnapshotSlot {
  size_t bytes{0};
  WakeSnapshotMeta meta{};
  uint32_t epoch{0};
};

// Coordinates up to two snapshot buffers between the main/audio freeze path and
// the background HTTP upload task. Full wakes take priority over near-misses:
// an in-flight near-miss upload never drops a subsequent wake snapshot, and a
// queued wake snapshot is never overwritten by a near-miss.
class SnapshotQueue {
 public:
  static constexpr int kMaxSlots = 2;

  explicit SnapshotQueue(int slot_count = kMaxSlots) { this->reset_slots(slot_count); }

  void reset_slots(int slot_count) {
    if (slot_count < 1) {
      slot_count = 1;
    } else if (slot_count > kMaxSlots) {
      slot_count = kMaxSlots;
    }
    this->slot_count_ = slot_count;
    this->active_slot_ = -1;
    this->pending_slot_ = -1;
    this->flush_pending_ = false;
    for (int i = 0; i < kMaxSlots; ++i) {
      this->slots_[i] = SnapshotSlot{};
    }
  }

  int slot_count() const { return this->slot_count_; }
  int active_slot() const { return this->active_slot_; }
  int pending_slot() const { return this->pending_slot_; }
  bool flush_pending() const { return this->flush_pending_; }
  uint32_t epoch() const { return this->upload_epoch_; }

  const SnapshotSlot &slot(int index) const { return this->slots_[index]; }

  // Called immediately when a full wake starts (before its post-wake tail
  // finishes) so an active upload finishing mid-turn will not chain-start a
  // new upload until Assist returns to idle and calls request_flush().
  void on_wake_started() { this->flush_pending_ = false; }

  // Choose a buffer index to copy audio into without touching active_slot_.
  // Returns -1 if no slot can be acquired without violating priority.
  int acquire_freeze_slot(bool is_wake) {
    if (is_wake) {
      this->flush_pending_ = false;
    } else if (this->pending_slot_ >= 0 && this->slots_[this->pending_slot_].meta.is_wake()) {
      return -1;
    }

    if (this->pending_slot_ >= 0 && this->pending_slot_ != this->active_slot_) {
      return this->pending_slot_;
    }
    for (int i = 0; i < this->slot_count_; ++i) {
      if (i != this->active_slot_) {
        return i;
      }
    }
    return -1;
  }

  void commit_freeze(int slot, size_t bytes, WakeSnapshotMeta meta) {
    this->slots_[slot].bytes = bytes;
    this->slots_[slot].meta = std::move(meta);
    this->slots_[slot].epoch = this->upload_epoch_;
    this->pending_slot_ = slot;
  }

  // Request upload of any pending snapshot once the device is idle.
  // Returns the slot index to hand to the worker thread, or -1 if the worker
  // is already active (deferred via flush_pending_) or nothing is queued.
  int request_flush(bool suspended) {
    if (suspended || this->pending_slot_ < 0) {
      return -1;
    }
    if (this->active_slot_ >= 0) {
      this->flush_pending_ = true;
      return -1;
    }
    this->active_slot_ = this->pending_slot_;
    this->pending_slot_ = -1;
    this->flush_pending_ = false;
    this->slots_[this->active_slot_].epoch = this->upload_epoch_;
    return this->active_slot_;
  }

  // Called by the worker thread when active_slot_ finishes uploading.
  // Returns the next slot index to upload immediately if a flush was deferred
  // while active_slot_ was busy, or -1 to go back to sleep.
  int finish_active_and_next(bool suspended) {
    if (this->active_slot_ >= 0) {
      this->slots_[this->active_slot_].bytes = 0;
      this->active_slot_ = -1;
    }
    if (!suspended && this->flush_pending_ && this->pending_slot_ >= 0) {
      this->active_slot_ = this->pending_slot_;
      this->pending_slot_ = -1;
      this->flush_pending_ = false;
      this->slots_[this->active_slot_].epoch = this->upload_epoch_;
      return this->active_slot_;
    }
    this->flush_pending_ = false;
    return -1;
  }

  // Invalidate any in-flight upload and discard any staged snapshot (mute,
  // suspend, or collection disabled).
  uint32_t discard() {
    ++this->upload_epoch_;
    if (this->pending_slot_ >= 0) {
      this->slots_[this->pending_slot_].bytes = 0;
      this->pending_slot_ = -1;
    }
    this->flush_pending_ = false;
    return this->upload_epoch_;
  }

 private:
  int slot_count_{kMaxSlots};
  int active_slot_{-1};
  int pending_slot_{-1};
  bool flush_pending_{false};
  uint32_t upload_epoch_{0};
  SnapshotSlot slots_[kMaxSlots]{};
};

}  // namespace esphome::wake_audio_upload
