#pragma once

#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <cstring>

namespace esphome::wake_heads {

// Matches an approved pronunciation, never a person. Input is the existing
// microWakeWord frontend's quantized 40 bins every 10 ms. No PCM is retained.
class PersonalWake {
 public:
  static constexpr size_t FEATURES = 40;
  static constexpr size_t MAX_TEMPLATES = 12;
  static constexpr size_t STEPS = 16;
  static constexpr size_t BANDS = FEATURES / 2;
  static constexpr size_t TEMPLATE_BYTES = STEPS * BANDS;
  static constexpr size_t RECORD_BYTES = TEMPLATE_BYTES + sizeof(float);

  // Flash layout: all signed templates, then all little-endian float32 cutoffs.
  // No unaligned float access. A rejected replacement also revokes the old bank.
  bool configure(const uint8_t *bank, size_t bytes) {
    static_assert(sizeof(float) == 4);
    this->reset();
    this->count_ = 0;
    if (!bank || bytes == 0 || bytes > MAX_TEMPLATES * RECORD_BYTES || bytes % RECORD_BYTES != 0) {
      return false;
    }
    const size_t count = bytes / RECORD_BYTES;
    std::memcpy(this->cutoffs_, bank + count * TEMPLATE_BYTES, count * sizeof(float));
    for (size_t k = 0; k < count; ++k) {
      if (!(this->cutoffs_[k] > 0 && this->cutoffs_[k] < 1)) {
        return false;
      }
      for (size_t t = 0; t < STEPS; ++t) {
        int power = 0;
        for (size_t b = 0; b < BANDS; ++b) {
          const int v = static_cast<int8_t>(bank[k * TEMPLATE_BYTES + t * BANDS + b]);
          power += v * v;
        }
        this->scale_[k][t] = 1.0f / (STEPS * std::sqrt(float(std::max(1, power))));
      }
    }
    this->bank_ = bank;
    this->count_ = count;
    return true;
  }

  void reset() {
    std::memset(this->history_, 0, sizeof(this->history_));
    std::fill_n(this->partial_, BANDS, 0);
    this->pos_ = this->available_ = this->stride_ = 0;
    this->latched_ = false;
  }

  // On a hit, report the matching cutoff on the collector's 0..255 scale.
  // Zero is reserved for no match. Thresholds are compared at full precision.
  uint8_t push(const int8_t *features) {
    if (this->count_ == 0) return 0;
    for (size_t b = 0; b < BANDS; ++b) {
      this->partial_[b] += features[2 * b] + features[2 * b + 1];
    }
    if (++this->stride_ != 3) return 0;
    this->stride_ = 0;
    int total = 0;
    for (int v : this->partial_) total += v;
    for (size_t b = 0; b < BANDS; ++b) {
      this->history_[this->pos_][b] = int(BANDS) * this->partial_[b] - total;
      this->partial_[b] = 0;
    }
    this->pos_ = (this->pos_ + 1) % HISTORY;
    if (this->available_ < HISTORY) ++this->available_;
    for (unsigned width : {30, 36, 42, 48}) {
      if (this->available_ < width) break;
      if (uint8_t cutoff = this->match_(width)) {
        if (this->latched_) return 0;
        this->latched_ = true;
        return cutoff;
      }
    }
    // A partial stride isn't negative evidence: only rearm on a completed miss.
    this->latched_ = false;
    return 0;
  }

 private:
  static constexpr unsigned HISTORY = 48;

  uint8_t match_(unsigned width) const {
    int sums[BANDS]{};
    unsigned indices[STEPS];
    for (unsigned t = 0; t < STEPS; ++t) {
      // Nearest evenly spaced frame, including both endpoints of the window.
      indices[t] = (this->pos_ + HISTORY - width + (t * (width - 1) + 7) / 15) % HISTORY;
      for (size_t b = 0; b < BANDS; ++b) sums[b] += this->history_[indices[t]][b];
    }
    float scores[MAX_TEMPLATES]{};
    for (unsigned t = 0; t < STEPS; ++t) {
      int dots[MAX_TEMPLATES]{};
      float power = 0;
      for (size_t b = 0; b < BANDS; ++b) {
        // Center in both frequency and time. Every frame gets one vote,
        // independent of volume; a loud syllable cannot dominate the phrase.
        const int x = int(STEPS) * this->history_[indices[t]][b] - sums[b];
        power += float(x) * float(x);
        const uint8_t *v = this->bank_ + t * BANDS + b;
        for (size_t k = 0; k < this->count_; ++k) dots[k] += x * static_cast<int8_t>(v[k * TEMPLATE_BYTES]);
      }
      // The integer sums above replace means over six bins and both axes.
      const float inv = 1.0f / std::max(float(6 * BANDS * STEPS), std::sqrt(power));
      for (size_t k = 0; k < this->count_; ++k) scores[k] += float(dots[k]) * inv * this->scale_[k][t];
    }
    for (size_t k = 0; k < this->count_; ++k) {
      if (scores[k] > this->cutoffs_[k]) return std::max(1, int(this->cutoffs_[k] * 255));
    }
    return 0;
  }

  const uint8_t *bank_{nullptr};
  size_t count_{0};
  unsigned pos_{0}, available_{0}, stride_{0};
  bool latched_{false};
  int16_t partial_[BANDS]{};
  int16_t history_[HISTORY][BANDS]{};
  float scale_[MAX_TEMPLATES][STEPS]{};
  float cutoffs_[MAX_TEMPLATES]{};
};

}  // namespace esphome::wake_heads
