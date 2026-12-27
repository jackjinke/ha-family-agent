#pragma once

#include <algorithm>
#include <string>
#include <string_view>


#include "esphome/core/automation.h"
#include "esphome/core/component.h"
#include "proximity_socket.h"

#ifdef USE_PROXIMITY_WAKE_WS
#include <array>
#include <deque>

#include <mutex>
#include <vector>

#include "esphome/components/json/json_util.h"
#include "esphome/components/microphone/microphone.h"
#include "esphome/components/speaker/speaker.h"

#include "command_vad.h"
#ifdef USE_PROXIMITY_WAKE_PROBE
#include "wake_probe.h"
#endif

#endif

namespace esphome::proximity_wake {

class ProximityWake : public Component {
 public:
  Trigger<> *get_on_wake_grant_trigger() { return &this->wake_grant_; }
  Trigger<> *get_on_ready_trigger() { return &this->ready_; }
  Trigger<> *get_on_wake_yield_trigger() { return &this->wake_yield_; }
  Trigger<> *get_on_capture_end_trigger() { return &this->capture_end_; }
  Trigger<> *get_on_announce_start_trigger() { return &this->announce_start_; }
  Trigger<> *get_on_playback_start_trigger() { return &this->playback_start_; }
  Trigger<> *get_on_playback_stop_trigger() { return &this->playback_stop_; }
  Trigger<> *get_on_turn_idle_trigger() { return &this->turn_idle_; }

#ifdef USE_PROXIMITY_WAKE_WS
  void set_url(const std::string &url) { this->url_ = url; }
  void set_token(const std::string &token) { this->token_ = token; }
  void set_node_id(const std::string &node_id) { this->node_id_ = node_id; }
  void set_board_model(const std::string &board_model) { this->board_model_ = board_model; }
  void set_ca_certificate(const char *ca) { this->ca_certificate_ = ca; }
  void set_client_credentials(const char *certificate, const char *key) {
    this->client_certificate_ = certificate;
    this->client_key_ = key;
  }
  void set_firmware_version(const std::string &version) { this->firmware_version_ = version; }
  void set_language(const std::string &language) { this->language_ = language; }
  void set_microphone(microphone::Microphone *mic) { this->microphone_ = mic; }
  void set_speaker(speaker::Speaker *speaker) { this->speaker_ = speaker; }
  void set_full_duplex(bool enabled) { this->full_duplex_ = enabled; }
  void add_local_cue(const char *name, const uint8_t *pcm, size_t size);


  void setup() override;
  void loop() override;
  void dump_config() override;
  float get_setup_priority() const override { return setup_priority::AFTER_WIFI; }

  // I2S worker only. Does not allocate.
  void feed_audio(const uint8_t *data, size_t size);

  // Main loop only. False means no claim was sent.
  bool claim_wake(const std::string &phrase, bool gentle_vad = false, bool candidate = false);
  void listen_for_wake_probe(bool listening);
  bool start_follow_up();
  void on_cancel(const char *reason = "key1_cancel", bool preserve_probe = false);

  void on_playback_done(const char *status);
  bool ws_connected() const;
  bool is_configured() const { return true; }
  bool is_active() const { return this->phase_ != Phase::IDLE; }
  bool is_announcing() const { return this->phase_ == Phase::ANNOUNCING; }
  bool can_barge_in() const {
    return this->full_duplex_ && (this->phase_ == Phase::PROCESSING || this->phase_ == Phase::ANNOUNCING);
  }

  bool is_candidate_claim() const { return this->phase_ == Phase::CLAIMING && this->claim_is_candidate_; }
  bool was_candidate_wake() const { return this->claim_is_candidate_; }
  bool follow_up_armed() const { return this->phase_ == Phase::FOLLOW_UP_ARMED; }
  bool permits_rearm() const { return !this->is_active() || this->follow_up_armed(); }
  float noise_floor_dbfs() const { return this->published_noise_.load(std::memory_order_relaxed); }
  float recent_peak_dbfs() const { return this->published_recent_peak_.load(std::memory_order_relaxed); }
  bool has_recent_voice(bool gentle_vad = false) const {
    // Check an 800 ms window peak so TFLite MixConv + sliding-window lag (~350-700 ms)
    // does not miss the wake syllable when a hardware NS stage slams silence quickly.
    const float peak = this->published_recent_peak_.load(std::memory_order_relaxed);
    const float floor = std::max(this->published_noise_.load(std::memory_order_relaxed), -80.0f);
    return peak >= (gentle_vad ? std::max(floor + 3.5f, -74.0f) : std::max(floor + 4.5f, -74.0f));
  }


 private:
  enum class Phase { IDLE, CLAIMING, FOLLOW_UP_PENDING, CAPTURING, PROCESSING, FOLLOW_UP_ARMED, ANNOUNCING };
  enum class Vad : uint8_t { QUIET, SPEECH, END, WAKE_ONLY, NO_SPEECH, OVERFLOW };
  struct LocalCue {
    std::string name;
    const uint8_t *pcm{nullptr};
    size_t size{0};
  };
  struct PlaybackChunk {
    AudioBytes owned;
    const uint8_t *data{nullptr};
    size_t offset{0};
    size_t end{0};
    size_t capacity{0};
    uint32_t generation{0};
    bool is_placeholder{false};
  };

  void handle_message_(JsonObject root);
  void handle_announce_message_(std::string_view type, JsonObject root);
  void send_announce_ack_(const char *announce_id, const char *status);
  void finish_announce_(const char *status);
  bool check_announce_timeout_(uint32_t now);
  void finish_playback_result_(const char *status);
  void start_capture_(const char *turn_id, bool is_follow_up, uint32_t vad_silence_ms, bool wake_probe = false,
                      uint32_t follow_up_wait_ms = 0);
  void arm_capture_(bool is_follow_up, uint32_t vad_silence_ms, bool wake_probe, uint32_t follow_up_wait_ms);
  uint32_t stop_capture_();
  void finish_capture_(bool wake_only);
  void observe_audio_(const uint8_t *data, size_t size, uint32_t capture, bool allow_wake_only = true);
  void queue_playback_(JsonObject root, uint32_t generation);
  void queue_local_cue_(std::string_view cue_name, uint32_t generation);
  void pump_playback_();
  void stop_playback_();
  void clear_turn_(bool preserve_probe = false);

  bool renew_lease_(uint32_t sent_at, uint32_t ttl_ms);
  bool expire_lease_(uint32_t now);
  void fail_turn_(const char *reason);
  bool send_(const char *type, const json::json_build_t &fields, uint32_t flush_capture = 0);
  void set_claim_fields_(JsonObject root) const;
#ifdef USE_PROXIMITY_WAKE_PROBE
  bool send_claim_probe_();
#endif

  ProximitySocket socket_;
  std::string url_;
  std::string token_;
  std::string node_id_;
  std::string board_model_;
  std::string firmware_version_;
  std::string language_;
  const char *ca_certificate_{nullptr};
  const char *client_certificate_{nullptr};
  const char *client_key_{nullptr};
  microphone::Microphone *microphone_{nullptr};
  speaker::Speaker *speaker_{nullptr};
  bool socket_started_{false};
  uint32_t connection_{0};
  bool hello_acked_{false};
  uint32_t next_claim_id_{0};
  uint32_t claim_id_{0};
  uint32_t group_generation_{0};
  uint32_t active_generation_{0};
  std::string lease_id_;
  std::string turn_id_;
  std::string announce_id_;
  std::string hub_conversation_id_;
  static constexpr uint32_t ANNOUNCE_INACTIVITY_TIMEOUT_MS = 8000;
  float saved_volume_{0.0f};
  bool saved_volume_valid_{false};
  uint32_t announce_last_activity_ms_{0};
  Phase phase_{Phase::IDLE};

  uint32_t claim_sent_at_{0};
  bool gentle_vad_for_claim_{false};
  bool claim_is_candidate_{false};
  bool claim_verified_{false};
  bool claim_sent_probe_{false};
  std::string claim_phrase_;
  static constexpr size_t CLAIM_BUF_CAPACITY = 32000;  // 1 s of 16 kHz mono PCM16.
  static constexpr size_t FOLLOW_UP_DISCARD_BYTES = 2560;  // 80 ms of 16 kHz mono PCM16.
  // Serializes the audio producer and VAD state across the prebuffer-to-live handoff.
  std::mutex claim_buf_mu_;
  std::atomic<bool> claim_buf_active_{false};
  AudioBytes claim_buf_;
  size_t claim_buf_write_{0};
  size_t claim_buf_valid_{0};
  size_t capture_discard_bytes_{0};
#ifdef USE_PROXIMITY_WAKE_PROBE
  WakeProbe wake_probe_;
#endif
  uint32_t follow_up_sent_at_{0};
  uint32_t capture_started_at_{0};
  uint32_t lease_deadline_ms_{0};
  uint32_t lease_ttl_ms_{30000};
  uint32_t heartbeat_interval_{0};
  uint32_t heartbeat_due_at_{0};
  struct PendingHeartbeat {
    uint32_t req_id{0};
    uint32_t sent_at{0};
  };
  static constexpr size_t MAX_PENDING_HEARTBEATS = 4;
  PendingHeartbeat pending_heartbeats_[MAX_PENDING_HEARTBEATS]{};
  uint32_t heartbeat_seq_{0};
  std::atomic<uint32_t> capture_{0};
  std::atomic<Vad> vad_{Vad::QUIET};
  std::atomic<bool> capture_is_follow_up_{false};
  std::atomic<bool> capture_gentle_vad_{false};
  std::atomic<unsigned> end_silence_windows_{55};
  std::atomic<unsigned> start_silence_windows_{375};
  uint32_t next_capture_{0};
  uint32_t observed_capture_{0};
  unsigned capture_windows_{0};
  unsigned onset_windows_{0};
  unsigned speech_windows_{0};
  unsigned quiet_windows_{0};
  unsigned keep_run_{0};
  bool heard_speech_{false};
  float sample_squares_{0.0f};
  unsigned sample_count_{0};
  VadBandpass vad_bp_{};

  float noise_floor_{-60.0f};
  float speech_rms_{-90.0f};
  float capture_peak_dbfs_{-90.0f};
  static constexpr size_t RECENT_PEAK_WINDOWS = 40;  // 800 ms at 20 ms/window.
  std::array<float, RECENT_PEAK_WINDOWS> recent_db_{};
  size_t recent_db_idx_{0};
  size_t recent_db_count_{0};
  std::atomic<float> published_noise_{-60.0f};
  std::atomic<float> published_rms_{-90.0f};
  std::atomic<float> published_recent_peak_{-90.0f};
  std::atomic<float> published_capture_peak_{-90.0f};
  void push_recent_peak_(float dbfs) {
    this->recent_db_[this->recent_db_idx_] = dbfs;
    this->recent_db_idx_ = (this->recent_db_idx_ + 1) % RECENT_PEAK_WINDOWS;
    if (this->recent_db_count_ < RECENT_PEAK_WINDOWS) ++this->recent_db_count_;
    this->published_recent_peak_.store(
        *std::max_element(this->recent_db_.begin(), this->recent_db_.begin() + this->recent_db_count_),
        std::memory_order_relaxed);
  }
  void reset_recent_peak_() {
    this->recent_db_idx_ = this->recent_db_count_ = 0;
    this->published_recent_peak_.store(this->noise_floor_, std::memory_order_relaxed);
  }


  std::vector<LocalCue> local_cues_;
  std::deque<PlaybackChunk> playback_;
  size_t playback_bytes_{0};
  uint32_t playback_queued_at_{0};
  uint32_t playback_started_at_{0};
  bool playback_open_{false};
  bool draining_{false};
  bool turn_done_{false};
  bool silent_done_{false};
  bool continue_conversation_{false};
  bool full_duplex_{false};
  bool played_audio_{false};
  bool played_reply_{false};

#endif
  Trigger<> wake_grant_;
  Trigger<> ready_;
  Trigger<> wake_yield_;
  Trigger<> capture_end_;
  Trigger<> announce_start_;
  Trigger<> playback_start_;

  Trigger<> playback_stop_;
  Trigger<> turn_idle_;
};

}  // namespace esphome::proximity_wake
