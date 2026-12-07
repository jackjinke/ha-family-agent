#pragma once

#include <atomic>
#include <cstddef>
#include <cstdint>
#include <mutex>
#include <string>

#include "esphome/core/component.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"

namespace esphome::wake_audio_upload {

struct WakeSnapshotMeta {
  std::string trigger_kind{"wake"};
  std::string phrase;
  float mic_gain_db{0.0f};
  uint8_t cutoff_u8{0};
  uint32_t pre_roll_ms{0};
  uint32_t tail_ms{0};
  uint32_t duration_ms{0};
  uint32_t boot_session{0};
  uint32_t trigger_seq{0};
  uint32_t uptime_ms{0};
};

class WakeAudioUpload : public Component {
 public:
  void set_url(const std::string &url) { this->url_ = url; }
  void set_token(const std::string &token) { this->token_ = token; }
  void set_ca_certificate(const char *certificate) { this->ca_certificate_ = certificate; }
  void set_device_id(const std::string &device_id) { this->device_id_ = device_id; }
  void set_firmware_version(const std::string &version) { this->firmware_version_ = version; }
  void set_pre_roll_ms(uint32_t ms) { this->pre_roll_ms_ = ms; }
  void set_tail_ms(uint32_t ms) { this->tail_ms_ = ms; }
  void set_near_miss_pre_roll_ms(uint32_t ms) { this->near_miss_pre_roll_ms_ = ms; }
  void set_near_miss_holdoff_ms(uint32_t ms) { this->near_miss_holdoff_ms_ = ms; }
  void set_near_miss_cooldown_ms(uint32_t ms) { this->near_miss_cooldown_ms_ = ms; }
  void set_sample_rate(uint32_t rate) { this->sample_rate_ = rate; }
  void set_enabled(bool enabled);
  void set_suspended(bool suspended);
  void set_near_miss_enabled(bool enabled);

  bool is_configured() const { return this->configured_; }
  bool is_enabled() const { return this->enabled_; }
  bool is_near_miss_enabled() const { return this->near_miss_enabled_; }
  void setup() override;
  void loop() override;
  void dump_config() override;
  float get_setup_priority() const override { return setup_priority::AFTER_WIFI; }

  // Called on the I2S microphone worker task. Must never block on network I/O.
  void feed_audio(const uint8_t *data, size_t len);

  // Called on the ESPHome main loop when micro_wake_word fires a full wake.
  void on_wake_detected(const std::string &phrase, float mic_gain_db, uint8_t cutoff_u8);

  // Called on the ESPHome main loop when the shadow low-confidence model fires.
  // Deferred by near_miss_holdoff_ms_ and cancelled if a full wake arrives first.
  void on_near_miss_detected(const std::string &phrase, float mic_gain_db, uint8_t cutoff_u8);
  // Reset rolling buffer on mute, playback, OTA, or Wi-Fi disconnect.
  // If freeze_pending_tail is true, complete any active post-wake tail first.
  void reset_ring(bool freeze_pending_tail, bool zero_memory);

  // Trigger async HTTP upload of any frozen snapshot once Assist & speaker are idle.
  void flush_if_idle();

 protected:
  void freeze_snapshot_locked_();
  bool freeze_buffer_locked_(size_t pre_bytes, size_t tail_bytes, WakeSnapshotMeta meta);
  static void upload_task_entry_(void *param);
  void upload_task_loop_();
  bool upload_snapshot_(const uint8_t *pcm, size_t pcm_bytes, const WakeSnapshotMeta &meta, uint32_t epoch);
  void discard_snapshot_();
  static std::string url_encode_(const std::string &input);
  std::string url_;
  std::string token_;
  const char *ca_certificate_{nullptr};
  std::string device_id_;
  std::string firmware_version_;
  uint32_t pre_roll_ms_{20000};
  uint32_t tail_ms_{200};
  uint32_t near_miss_pre_roll_ms_{8000};
  uint32_t near_miss_holdoff_ms_{1500};
  uint32_t near_miss_cooldown_ms_{25000};
  uint32_t sample_rate_{16000};

  bool configured_{false};
  bool enabled_{true};
  bool near_miss_enabled_{true};
  std::atomic<bool> suspended_{false};
  std::atomic<uint32_t> upload_epoch_{0};

  size_t bytes_per_ms_{32};
  size_t pre_roll_bytes_{0};
  size_t tail_bytes_{0};
  size_t near_miss_pre_roll_bytes_{0};
  size_t near_miss_holdoff_bytes_{0};
  size_t ring_capacity_{0};

  uint8_t *ring_buf_{nullptr};
  size_t ring_write_pos_{0};
  size_t ring_valid_bytes_{0};

  bool tail_active_{false};
  size_t tail_remaining_bytes_{0};
  uint32_t tail_deadline_ms_{0};
  size_t pre_roll_bytes_at_wake_{0};
  size_t tail_bytes_captured_{0};
  WakeSnapshotMeta pending_meta_{};

  bool near_miss_pending_{false};
  uint32_t near_miss_deadline_ms_{0};
  size_t near_miss_pre_bytes_{0};
  size_t near_miss_tail_captured_{0};
  WakeSnapshotMeta near_miss_meta_{};
  bool has_near_miss_{false};
  uint32_t last_near_miss_ms_{0};
  uint8_t *snap_buf_{nullptr};
  size_t snap_bytes_{0};
  WakeSnapshotMeta snap_meta_{};
  bool snap_ready_{false};
  bool upload_in_progress_{false};
  uint32_t queued_epoch_{0};

  uint32_t boot_session_{0};
  uint32_t trigger_seq_{0};

  std::mutex ring_mutex_;
  std::mutex snap_mutex_;
  SemaphoreHandle_t upload_sem_{nullptr};
  TaskHandle_t upload_task_{nullptr};
};

}  // namespace esphome::wake_audio_upload
