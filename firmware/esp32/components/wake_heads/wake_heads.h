#pragma once

#include "esphome/core/automation.h"
#include "esphome/core/component.h"
#include "esphome/core/defines.h"

#ifdef USE_WAKE_HEADS
#include <atomic>
#include <memory>
#include <mutex>

#include <freertos/FreeRTOS.h>
#include <freertos/queue.h>
#include <freertos/task.h>

#include "esphome/components/micro_wake_word/micro_wake_word.h"
#include "esphome/components/ring_buffer/ring_buffer.h"
#include "wake_decision.h"
#ifdef USE_PERSONAL_WAKE
#include "personal_wake.h"
#endif
#endif

namespace esphome::wake_heads {

class WakeHeads : public Component {
 public:
  // Board main loop owns the mic reference; the I2S callback only queues PCM.
#ifdef USE_WAKE_HEADS
  void start();
  void stop();
  void feed_audio(const uint8_t *data, size_t size);
  bool is_running() const { return (this->epoch_.load() & 1u) != 0; }

  void setup() override;
  void loop() override;
  void dump_config() override;
  float get_setup_priority() const override { return setup_priority::AFTER_CONNECTION; }

  void set_microphone(microphone::Microphone *microphone) { this->microphone_ = microphone; }
  void set_scalar_detector(micro_wake_word::MicroWakeWord *detector) { this->scalar_detector_ = detector; }
#ifdef USE_PERSONAL_WAKE
  void set_personal_bank(const uint8_t *data, size_t bytes) {
    if (!this->personal_.configure(data, bytes)) this->mark_failed();
  }
#endif
  void set_model(const uint8_t *model, size_t size, size_t arena) {
    this->model_ = model;
    this->model_size_ = size;
    this->arena_size_ = arena;
  }
  void set_cutoffs(uint8_t general, uint8_t child, uint8_t confusable, uint8_t candidate) {
    this->cutoffs_ = {general, child, confusable, candidate};
  }
  Trigger<uint8_t, bool, bool> *get_decision_trigger() { return &this->decision_; }
  Trigger<> *get_failure_trigger() { return &this->failure_; }

 private:
  struct Event {
    uint32_t epoch;
    uint8_t cutoff;
    bool gentle;
    bool candidate;
  };

  static void task_entry_(void *self);
  void task_loop_();
  void detect_(uint32_t epoch);
  void emit_(Event event);
  void fail_(const char *reason);

  microphone::Microphone *microphone_{nullptr};
  micro_wake_word::MicroWakeWord *scalar_detector_{nullptr};
  micro_wake_word::WakeWordModel *scalar_{nullptr};
  const uint8_t *model_{nullptr};
  size_t model_size_{0};
  size_t arena_size_{0};
  Thresholds cutoffs_{};
  Trigger<uint8_t, bool, bool> decision_;
  Trigger<> failure_;
  QueueHandle_t events_{nullptr};
  TaskHandle_t task_{nullptr};
  std::unique_ptr<ring_buffer::RingBuffer> audio_;
  std::mutex writer_;
  std::atomic<uint32_t> accepting_epoch_{0};  // Epoch fences audio and results after stop/rearm.
  std::atomic<uint32_t> epoch_{0};
  std::atomic<bool> overflow_{false};
  std::atomic<bool> failed_{false};
  bool shadow_disabled_{false};  // Inference task only.
#ifdef USE_PERSONAL_WAKE
  PersonalWake personal_;
#endif
#else
  void start() {}
  void stop() {}
  void feed_audio(const uint8_t *, size_t) {}
  bool is_running() const { return false; }
#endif
};

}  // namespace esphome::wake_heads
