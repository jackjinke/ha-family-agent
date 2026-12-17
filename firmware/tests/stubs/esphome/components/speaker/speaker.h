#pragma once
#include <cstddef>
#include <cstdint>

namespace esphome::audio {
struct AudioStreamInfo {
  AudioStreamInfo(uint8_t bits = 16, uint8_t ch = 1, uint32_t rate = 16000)
      : bits_per_sample(bits), channels(ch), sample_rate(rate) {}
  uint8_t bits_per_sample;
  uint8_t channels;
  uint32_t sample_rate;
};
}  // namespace esphome::audio

namespace esphome::speaker {
class Speaker {
 public:
  void set_audio_stream_info(audio::AudioStreamInfo info) { this->info = info; }
  void start() {
    ++this->start_calls;
    this->stopped = false;
    this->running = true;
  }
  void finish() {
    ++this->finish_calls;
    if (this->auto_stop_on_finish) {
      this->running = false;
      this->stopped = true;
    }
  }
  void stop() {
    ++this->stop_calls;
    this->running = false;
    this->stopped = true;
  }
  size_t play(const uint8_t * /*data*/, size_t len, uint32_t /*ticks*/ = 0) {
    if (!this->running || this->paused) {
      return 0;
    }
    const size_t n = (this->max_write > 0 && len > this->max_write) ? this->max_write : len;
    this->bytes_written += n;
    return n;
  }
  bool is_running() const { return this->running; }
  bool is_stopped() const { return this->stopped; }
  bool get_pause_state() const { return this->paused; }
  float get_volume() const { return this->volume; }
  void set_volume(float v) { this->volume = v; }

  audio::AudioStreamInfo info{};
  float volume{1.0f};
  bool running{false};
  bool stopped{true};
  bool paused{false};
  bool auto_stop_on_finish{true};
  size_t max_write{0};  // 0 = accept entire write
  size_t bytes_written{0};
  int start_calls{0};
  int finish_calls{0};
  int stop_calls{0};
};
}  // namespace esphome::speaker
