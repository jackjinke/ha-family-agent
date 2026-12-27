#pragma once

#include <algorithm>
#include <cstdint>

namespace esphome::proximity_wake {

struct CommandVad {
  float onset_margin;
  float keep_margin;
  float min_floor_clamp;   // Guards digital-zero noise gates (e.g. hardware NS) without imposing a high dBFS plateau.
  float peak_drop_db;      // Drop below active speaker peak treated as background tail.
  float peak_floor_cap;    // Never raise peak-relative floor above this dBFS so quiet words survive.
  unsigned onset_windows;  // Consecutive windows required to latch real speech onset.
  unsigned keep_run_windows;
  unsigned min_speech_windows;
  unsigned wake_pause;
  unsigned wake_pause_max;
  unsigned min_end_silence;

  constexpr unsigned end_windows(uint32_t requested_ms) const {
    const unsigned requested = requested_ms >= 500 && requested_ms <= 3000 ? (requested_ms + 19) / 20 : 55;
    return std::max(min_end_silence, requested);
  }

  // Smoothly tighten trailing silence on very long captures (>7.5s / >10.5s)
  // while preserving full requested_ms during normal multi-clause speech.
  constexpr unsigned effective_end_windows(unsigned base_end, unsigned capture_windows, unsigned speech_windows) const {
    unsigned req = base_end;
    if (capture_windows >= 525) {  // >= 10.5 s
      const unsigned cap = min_end_silence > 0 ? 48U : 38U;
      req = std::min(req, cap);
    } else if (capture_windows >= 375) {  // >= 7.5 s
      const unsigned cap = min_end_silence > 0 ? 58U : 48U;
      req = std::min(req, cap);
    }
    if (speech_windows < min_speech_windows) {
      return std::max(req, base_end + 30U);
    }
    return req;
  }
};

// Windows are 20 ms. Thresholds are relative to auto-tracked noise floor and per-turn
// speech peak so boards with different mic gains/DSP behave consistently without calibration.
constexpr CommandVad command_vad(bool gentle) {
  return gentle ? CommandVad{3.0f, 2.0f, -80.0f, 24.0f, -46.0f, 3, 2, 6, 50, 65, 75}
                : CommandVad{4.5f, 3.5f, -80.0f, 21.0f, -46.0f, 3, 3, 6, 35, 48, 0};
}

constexpr unsigned follow_up_start_windows(uint32_t wait_ms) {
  if (wait_ms >= 1500 && wait_ms <= 15000) {
    return (wait_ms + 19) / 20;
  }
  return 375;  // 7.50 s default when hub omits follow_up_wait_ms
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

