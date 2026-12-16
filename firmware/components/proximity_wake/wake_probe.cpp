#include "wake_probe.h"

#ifdef USE_PROXIMITY_WAKE_PROBE
#include <algorithm>
#include <cstring>
#include <utility>

#include "esphome/core/hal.h"
#include "esphome/core/log.h"

namespace esphome::proximity_wake {

void WakeProbe::listen(bool enabled) {
  std::lock_guard<std::mutex> lock(this->mutex_);
  if (enabled && this->listening_.load(std::memory_order_relaxed)) {
    return;
  }
  this->write_ = 0;
  this->valid_ = 0;
  if (enabled) {
    this->pcm_.reset(static_cast<uint8_t *>(heap_caps_malloc(CAPACITY, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT)));
    if (!this->pcm_) {
      ESP_LOGW("wake_probe", "No PSRAM for optional wake probe");
    }
  } else {
    this->pcm_.reset();
  }
  this->listening_.store(this->pcm_ != nullptr, std::memory_order_relaxed);
}

void WakeProbe::feed(const uint8_t *data, size_t size) {
  if (size == 0 || !this->listening_.load(std::memory_order_relaxed)) {
    return;
  }
  std::unique_lock<std::mutex> lock(this->mutex_, std::try_to_lock);
  if (!lock.owns_lock() || !this->listening_.load(std::memory_order_relaxed)) {
    return;
  }
  const uint32_t now = millis();
  if (now - this->last_audio_ms_ > MAX_AUDIO_GAP_MS) {
    this->write_ = this->valid_ = 0;
  }
  this->last_audio_ms_ = now;
  if (size >= CAPACITY) {
    data += size - CAPACITY;
    size = CAPACITY;
  }
  const size_t contiguous = std::min(size, CAPACITY - this->write_);
  memcpy(this->pcm_.get() + this->write_, data, contiguous);
  if (contiguous != size) {
    memcpy(this->pcm_.get(), data + contiguous, size - contiguous);
  }
  this->write_ = (this->write_ + size) % CAPACITY;
  this->valid_ = std::min(CAPACITY, this->valid_ + size);
}

void WakeProbe::freeze(bool acoustic_wake) {
  std::lock_guard<std::mutex> lock(this->mutex_);
  this->listening_.store(false, std::memory_order_relaxed);
  if (!acoustic_wake || this->valid_ == 0 || millis() - this->last_audio_ms_ > MAX_AUDIO_GAP_MS) {
    this->pcm_.reset();
    this->write_ = this->valid_ = 0;
  }
}

WakeSnippet WakeProbe::take(bool granted) {
  std::lock_guard<std::mutex> lock(this->mutex_);
  this->listening_.store(false, std::memory_order_relaxed);
  WakeSnippet result;
  if (granted && this->valid_ != 0) {
    result = WakeSnippet{std::move(this->pcm_), this->valid_, this->valid_ == CAPACITY ? this->write_ : 0};
  } else {
    this->pcm_.reset();
  }
  this->write_ = this->valid_ = 0;
  return result;
}

}  // namespace esphome::proximity_wake
#endif
