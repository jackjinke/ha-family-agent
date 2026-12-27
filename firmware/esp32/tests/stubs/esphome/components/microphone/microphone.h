#pragma once
namespace esphome::microphone {
class Microphone {
 public:
  bool is_stopped() const { return this->stopped_; }
  void stop() { this->stopped_ = true; }
  void start() { this->stopped_ = false; }
  bool stopped_{true};
};
}  // namespace esphome::microphone
