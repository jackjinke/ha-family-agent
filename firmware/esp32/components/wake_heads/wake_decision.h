#pragma once

#include <array>
#include <cstddef>
#include <cstdint>

namespace esphome::wake_heads {

using Scores = std::array<uint8_t, 3>;

enum class Route : uint8_t { NONE, GENERAL, CHILD, CANDIDATE, VETOED };

struct Thresholds {
  uint8_t general;
  uint8_t child;
  uint8_t confusable;
  uint8_t candidate;
};

struct Decision {
  Route route{Route::NONE};
  uint8_t cutoff{0};
  bool gentle{false};
  Scores mean{};

  bool is_wake() const { return this->route == Route::GENERAL || this->route == Route::CHILD; }
};

class WakeDecision {
 public:
  explicit WakeDecision(Thresholds cutoffs) : cutoffs_(cutoffs) {}

  Decision push(Scores scores) {
    for (size_t head = 0; head < scores.size(); ++head) {
      this->sum_[head] += int(scores[head]) - this->history_[this->next_][head];
    }
    this->history_[this->next_] = scores;
    this->next_ = (this->next_ + 1) % WINDOW;
    if (this->filled_ < WINDOW && ++this->filled_ < WINDOW) {
      return {};
    }

    const bool general = this->above_(0, this->cutoffs_.general);
    const bool child = this->above_(1, this->cutoffs_.child);
    const bool veto = this->above_(2, this->cutoffs_.confusable);
    const Scores mean{uint8_t(this->sum_[0] / WINDOW), uint8_t(this->sum_[1] / WINDOW),
                      uint8_t(this->sum_[2] / WINDOW)};
    if ((general || child) && !veto) {
      if (this->wake_seen_) {
        return {};
      }
      this->wake_seen_ = this->candidate_seen_ = true;
      // The general model can authorize the wake even when the child head is also high.
      // Either head can independently request the gentler command VAD.
      return {general ? Route::GENERAL : Route::CHILD, general ? this->cutoffs_.general : this->cutoffs_.child,
              child, mean};
    }
    if (this->above_(0, this->cutoffs_.candidate) || this->above_(1, this->cutoffs_.candidate)) {
      if (!this->candidate_seen_) {
        this->candidate_seen_ = true;
        return {veto ? Route::VETOED : Route::CANDIDATE, this->cutoffs_.candidate, false, mean};
      }
    } else {
      this->wake_seen_ = this->candidate_seen_ = false;
    }
    return {};
  }

 private:
  static constexpr size_t WINDOW = 4;

  bool above_(size_t head, uint8_t cutoff) const { return this->sum_[head] > WINDOW * cutoff; }

  Thresholds cutoffs_;
  std::array<Scores, WINDOW> history_{};
  std::array<unsigned, 3> sum_{};
  size_t next_{0};
  size_t filled_{0};
  bool wake_seen_{false};
  bool candidate_seen_{false};
};

}  // namespace esphome::wake_heads
