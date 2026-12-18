#pragma once

#include <algorithm>
#include <cstdint>

namespace esphome::proximity_wake {

struct CommandVad {
  float onset_margin;
  float onset_minimum;
  float keep_margin;
  float keep_minimum;
  unsigned wake_pause;
  unsigned wake_pause_max;
  unsigned min_end_silence;

  constexpr unsigned end_windows(uint32_t requested_ms) const {
    const unsigned requested = requested_ms >= 500 && requested_ms <= 3000 ? (requested_ms + 19) / 20 : 55;
    return std::max(min_end_silence, requested);
  }
};

// Windows are 20 ms. Pronunciation only selects capture tuning, not identity.
constexpr CommandVad command_vad(bool gentle) {
  return gentle ? CommandVad{2.5f, -64.0f, 1.5f, -67.0f, 50, 65, 80}
                : CommandVad{4.5f, -59.5f, 3.5f, -62.0f, 35, 48, 0};
}

// 1st-order 200 Hz - 3 kHz bandpass at 16 kHz for VAD/gate energy estimation only
// (rejects desk/AC rumble and sharp keystroke transients without altering STT PCM).
struct VadBandpass {
  static constexpr float HP_ALPHA = 0.9272060f;
  static constexpr float LP_ALPHA = 0.5408727f;
  float prev_x{0.0f};
  float hp_y{0.0f};
  float lp_y{0.0f};

  float process(float x) {
    this->hp_y = HP_ALPHA * (this->hp_y + x - this->prev_x);
    this->prev_x = x;
    this->lp_y += LP_ALPHA * (this->hp_y - this->lp_y);
    return this->lp_y;
  }
};

}  // namespace esphome::proximity_wake

