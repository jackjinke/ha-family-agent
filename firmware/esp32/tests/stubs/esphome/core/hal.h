#pragma once
#include <cstdint>

namespace esphome {
namespace test_clock {
inline uint32_t &now_ms() {
  static uint32_t v = 0;
  return v;
}
}  // namespace test_clock
inline uint32_t millis() { return test_clock::now_ms(); }
}  // namespace esphome
