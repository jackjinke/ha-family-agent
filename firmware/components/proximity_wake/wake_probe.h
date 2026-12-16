#pragma once

#include "esphome/core/defines.h"

#ifdef USE_PROXIMITY_WAKE_PROBE
#include <mutex>

#include "proximity_socket.h"

namespace esphome::proximity_wake {

struct WakeSnippet {
  AudioBytes pcm;
  size_t size{0};
  size_t start{0};
};

// A single, opt-in pre-wake buffer, independent of the recording collector.
// The I2S producer never waits; only the main loop can freeze or release it.
class WakeProbe {
 public:
  void listen(bool enabled);
  void feed(const uint8_t *data, size_t size);
  void freeze(bool acoustic_wake);
  WakeSnippet take(bool granted);

 private:
  static constexpr size_t CAPACITY = 1600 * 32;
  static constexpr uint32_t MAX_AUDIO_GAP_MS = 250;
  static_assert(CAPACITY <= 64000 && CAPACITY % 2 == 0);

  std::mutex mutex_;
  std::atomic<bool> listening_{false};
  AudioBytes pcm_;
  size_t write_{0};
  size_t valid_{0};
  uint32_t last_audio_ms_{0};
};

}  // namespace esphome::proximity_wake
#endif
