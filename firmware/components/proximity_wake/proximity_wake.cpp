#include "proximity_wake.h"

#include "command_vad.h"

#ifdef USE_PROXIMITY_WAKE_WS

#include <algorithm>
#include <cmath>
#include <cstring>
#include <string_view>
#include <utility>

#include "esphome/core/hal.h"
#include "esphome/core/log.h"
#include "mbedtls/base64.h"

namespace esphome::proximity_wake {

static constexpr char TAG[] = "proximity_wake";
static constexpr unsigned WINDOW_SAMPLES = 320;                   // 20 ms at 16 kHz.
static constexpr size_t WINDOW_BYTES = WINDOW_SAMPLES * sizeof(int16_t);
static constexpr unsigned WAKE_TAIL_GUARD_WINDOWS = 6;            // 120 ms ignore wake tail/click.
static constexpr unsigned SPEECH_ONSET_WINDOWS = 2;               // 40 ms consecutive speech after wake.
static constexpr unsigned FOLLOW_UP_ONSET_WINDOWS = 2;            // 40 ms consecutive speech on follow-up.
static constexpr unsigned START_SILENCE_WINDOWS_FOLLOW_UP = 375;  // 7.50 s wait during follow-up.
static constexpr unsigned MAX_CAPTURE_WINDOWS = 750;              // 15.0 s max single utterance.
static constexpr uint32_t DECISION_TIMEOUT_MS = 2500;
static constexpr uint32_t CAPTURE_TIMEOUT_MS = 16000;
static constexpr size_t MAX_PLAYBACK_BYTES = 1024 * 1024;
static constexpr size_t MAX_PLAYBACK_CHUNKS = 256;
namespace {

uint16_t le16(const uint8_t *p) { return uint16_t(p[0]) | (uint16_t(p[1]) << 8); }
uint32_t le32(const uint8_t *p) { return uint32_t(le16(p)) | (uint32_t(le16(p + 2)) << 16); }

bool pcm_bounds(const uint8_t *wav, size_t size, size_t &begin, size_t &end) {
  if (size < 12 || memcmp(wav, "RIFF", 4) != 0 || memcmp(wav + 8, "WAVE", 4) != 0 ||
      le32(wav + 4) != size - 8) {
    return false;
  }
  bool pcm = false;
  for (size_t offset = 12; offset + 8 <= size;) {
    const auto *header = wav + offset;
    const size_t length = le32(header + 4);
    offset += 8;
    if (length > size - offset) {
      return false;
    }
    if (memcmp(header, "fmt ", 4) == 0) {
      const auto *format = wav + offset;
      pcm = length >= 16 && le16(format) == 1 && le16(format + 2) == 1 &&
            le32(format + 4) == 16000 && le16(format + 12) == 2 && le16(format + 14) == 16;
    } else if (memcmp(header, "data", 4) == 0) {
      begin = offset;
      end = offset + length;
      return pcm && length != 0 && (length & 1U) == 0;
    }
    offset += length + (length & 1U);
  }
  return false;
}

}  // namespace

void ProximityWake::setup() {
  this->socket_started_ = this->socket_.start(this->url_.c_str(), this->ca_certificate_, this->token_,
                                            this->client_certificate_, this->client_key_);
  if (!this->socket_started_) {
    ESP_LOGE(TAG, "Could not initialize nodelink");
    this->mark_failed();
  }
}

void ProximityWake::add_local_cue(const char *name, const uint8_t *pcm, size_t size) {
  if (name == nullptr || *name == '\0' || pcm == nullptr || size == 0) {
    return;
  }
  for (auto &cue : this->local_cues_) {
    if (cue.name == name) {
      cue.pcm = pcm;
      cue.size = size;
      return;
    }
  }
  this->local_cues_.push_back(LocalCue{name, pcm, size});
}

void ProximityWake::dump_config() {
  ESP_LOGCONFIG(TAG, "Proximity wake: %s (node %s, local_cues=%zu)",
                this->socket_started_ ? "configured" : "unavailable", this->node_id_.c_str(),
                this->local_cues_.size());
}

bool ProximityWake::ws_connected() const {
  return this->hello_acked_ && this->connection_ == this->socket_.connection();
}

bool ProximityWake::send_(const char *type, const json::json_build_t &fields, uint32_t flush_capture) {
  return this->socket_.send(json::build_json([&](JsonObject root) {
    root["type"] = type;
    fields(root);
  }), flush_capture);
}

void ProximityWake::listen_for_wake_probe(bool listening) {
#ifdef USE_PROXIMITY_WAKE_PROBE
  this->wake_probe_.listen(listening && this->ws_connected() && (!this->is_active() || this->can_barge_in()));
#endif
}

bool ProximityWake::claim_wake(const std::string &phrase, bool gentle_vad, bool candidate) {
  const bool promoting = this->is_candidate_claim() && !candidate;
  if (!promoting && this->is_active()) {
    this->on_cancel("fresh_wake", true);
  }
  if (!this->ws_connected()) {
    this->clear_turn_();
    this->listen_for_wake_probe(false);
    return false;
  }

  if (++this->next_claim_id_ == 0) {
    ++this->next_claim_id_;
  }
  this->claim_id_ = this->next_claim_id_;
  this->phase_ = Phase::CLAIMING;
  this->claim_sent_at_ = millis();
  this->gentle_vad_for_claim_ = gentle_vad;
  this->claim_is_candidate_ = candidate;
  this->claim_verified_ = false;
  this->claim_sent_probe_ = false;
  this->claim_phrase_ = phrase;
  if (!promoting) {
    {
      std::lock_guard<std::mutex> lock(this->claim_buf_mu_);
      if (!this->claim_buf_) {
        this->claim_buf_.reset(static_cast<uint8_t *>(
            heap_caps_malloc(CLAIM_BUF_CAPACITY, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT)));
      }
      this->claim_buf_write_ = this->claim_buf_valid_ = 0;
      if (this->claim_buf_) {
        this->claim_buf_active_.store(true, std::memory_order_release);
      }
    }
#ifdef USE_PROXIMITY_WAKE_PROBE
    const bool acoustic_wake = !phrase.empty() && !this->microphone_->get_mute_state();
    this->wake_probe_.freeze(acoustic_wake);
#endif
  }
#ifdef USE_PROXIMITY_WAKE_PROBE
  if (candidate && this->send_claim_probe_()) {
    return true;
  }
#endif
  if (!this->send_("wake_claim", [this](JsonObject root) { this->set_claim_fields_(root); })) {
    this->clear_turn_();
    return false;
  }
  return true;
}

void ProximityWake::set_claim_fields_(JsonObject root) const {
  const float rms = this->published_rms_.load(std::memory_order_relaxed);
  const float noise = this->published_noise_.load(std::memory_order_relaxed);
  root["node_id"] = this->node_id_;
  root["claim_id"] = this->claim_id_;
  root["confidence"] = this->claim_is_candidate_ ? "candidate" : "confident";
  if (!this->claim_phrase_.empty()) {
    root["wake_word"] = this->claim_phrase_;
  }
  root["speech_rms_db"] = rms;
  root["rms_dbfs"] = rms;
  root["noise_floor_db"] = noise;
  root["snr_db"] = rms - noise;
  root["client_ts_ms"] = this->claim_sent_at_;
}

#ifdef USE_PROXIMITY_WAKE_PROBE
bool ProximityWake::send_claim_probe_() {
  auto snippet = this->wake_probe_.take(true);
  if (!snippet.pcm) {
    return false;
  }
  auto header = json::build_json([this](JsonObject root) {
    root["type"] = "wake_claim";
    this->set_claim_fields_(root);
  });
  this->socket_.send_probe(std::move(header), std::move(snippet), 0);
  this->claim_sent_probe_ = true;
  return true;
}
#endif

bool ProximityWake::start_follow_up() {
  if (!this->follow_up_armed()) {
    return false;
  }
  if (this->expire_lease_(millis())) {
    return false;
  }
  if (!this->ws_connected()) {
    this->clear_turn_();
    return false;
  }
  this->phase_ = Phase::FOLLOW_UP_PENDING;
  this->follow_up_sent_at_ = millis();
  if (!this->send_("follow_up_start", [&](JsonObject root) {
        root["node_id"] = this->node_id_;
        root["hub_conversation_id"] = this->hub_conversation_id_;
        root["lease_id"] = this->lease_id_;
        root["generation"] = this->active_generation_;
      })) {
    this->clear_turn_();
    return false;
  }
  return true;
}

void ProximityWake::on_cancel(const char *reason, bool preserve_probe) {
  const bool was_announcing = this->phase_ == Phase::ANNOUNCING;
  const bool had_turn = this->is_active();
  this->phase_ = Phase::IDLE;
  this->stop_capture_();
  this->socket_.set_capture(0);
  if (was_announcing) {
    this->send_announce_ack_(this->announce_id_.c_str(), "cancelled");
  } else if (had_turn && this->ws_connected()) {
    this->send_("turn_cancel", [&](JsonObject root) {
      root["turn_id"] = this->turn_id_;
      root["lease_id"] = this->lease_id_;
      root["reason"] = reason;
    });
  }
  this->clear_turn_(preserve_probe);
}

void ProximityWake::clear_turn_(bool preserve_probe) {
  this->phase_ = Phase::IDLE;
  this->claim_id_ = 0;
  this->gentle_vad_for_claim_ = false;
  this->claim_is_candidate_ = this->claim_verified_ = this->claim_sent_probe_ = false;
  this->claim_phrase_.clear();
  this->claim_buf_active_.store(false, std::memory_order_release);
  this->stop_capture_();
  {
    std::lock_guard<std::mutex> lock(this->claim_buf_mu_);
    this->claim_buf_write_ = this->claim_buf_valid_ = 0;
    this->capture_discard_bytes_ = 0;
  }
#ifdef USE_PROXIMITY_WAKE_PROBE
  if (!preserve_probe) {
    this->wake_probe_.take(false);
  }
#endif

  this->active_generation_ = 0;
  this->lease_id_.clear();
  this->turn_id_.clear();
  this->announce_id_.clear();
  this->announce_last_activity_ms_ = 0;
  this->hub_conversation_id_.clear();
  this->lease_deadline_ms_ = 0;
  this->lease_ttl_ms_ = 30000;
  this->heartbeat_due_at_ = 0;
  for (auto &hb : this->pending_heartbeats_) {
    hb = {};
  }
  this->socket_.set_capture(0);
  this->stop_playback_();
}

bool ProximityWake::renew_lease_(uint32_t sent_at, uint32_t ttl_ms) {
  const bool first_grant = (this->lease_deadline_ms_ == 0);
  // Signed tick comparisons are unambiguous only within half the rollover period.
  this->lease_ttl_ms_ = ttl_ms <= uint32_t(INT32_MAX) ? ttl_ms : 0;
  // The hub cannot have granted the lease before our request was sent.
  uint32_t candidate = sent_at + this->lease_ttl_ms_;
  if (candidate == 0) {
    --candidate;  // Keep zero reserved for an absent lease.
  }
  if (first_grant || static_cast<int32_t>(candidate - this->lease_deadline_ms_) > 0) {
    this->lease_deadline_ms_ = candidate;
  }
  this->heartbeat_interval_ = std::max<uint32_t>(100, this->lease_ttl_ms_ / 3);
  const uint32_t next_due = sent_at + this->heartbeat_interval_;
  if (first_grant || static_cast<int32_t>(next_due - this->heartbeat_due_at_) > 0) {
    this->heartbeat_due_at_ = next_due;
  }
  return !this->expire_lease_(millis());
}
bool ProximityWake::expire_lease_(uint32_t now) {
  if (this->lease_deadline_ms_ == 0 || static_cast<int32_t>(now - this->lease_deadline_ms_) < 0) {
    return false;
  }
  ESP_LOGW(TAG, "Wake lease expired");
  this->clear_turn_();
  this->wake_yield_.trigger();
  return true;
}

void ProximityWake::fail_turn_(const char *reason) {
  ESP_LOGW(TAG, "Direct turn ended: %s", reason);
  this->on_cancel(reason);
  this->wake_yield_.trigger();
}

void ProximityWake::start_capture_(const char *turn_id, bool is_follow_up, uint32_t vad_silence_ms, bool wake_probe,
                                   uint32_t follow_up_wait_ms) {
  if (turn_id == nullptr || *turn_id == '\0') {
    this->fail_turn_("missing_turn_id");
    return;
  }
  this->turn_id_ = turn_id;
  this->phase_ = Phase::CAPTURING;
  this->capture_started_at_ = millis();
  this->arm_capture_(is_follow_up, vad_silence_ms, wake_probe, follow_up_wait_ms);
  // Acquire an RX listener before the board releases the wake detector's one.
  this->microphone_->start();
  this->wake_grant_.trigger();
}

void ProximityWake::arm_capture_(bool is_follow_up, uint32_t vad_silence_ms, bool wake_probe,
                                 uint32_t follow_up_wait_ms) {
  if (++this->next_capture_ == 0) {
    ++this->next_capture_;
  }
  const bool gentle = !is_follow_up && this->gentle_vad_for_claim_;
  this->capture_is_follow_up_.store(is_follow_up, std::memory_order_relaxed);
  this->capture_gentle_vad_.store(gentle, std::memory_order_relaxed);
  this->end_silence_windows_.store(command_vad(gentle).end_windows(vad_silence_ms), std::memory_order_relaxed);
  this->start_silence_windows_.store(follow_up_start_windows(follow_up_wait_ms), std::memory_order_relaxed);
  this->vad_.store(Vad::QUIET);
  this->socket_.set_capture(this->next_capture_);
#ifdef USE_PROXIMITY_WAKE_PROBE
  auto snippet = this->wake_probe_.take(wake_probe && !this->claim_sent_probe_ && !is_follow_up &&
                                      this->capture_started_at_ - this->claim_sent_at_ <= DECISION_TIMEOUT_MS &&
                                      !this->microphone_->get_mute_state());
  if (snippet.pcm) {
    auto header = json::build_json([&](JsonObject root) {
      root["type"] = "wake_probe";
      root["turn_id"] = this->turn_id_;
      root["lease_id"] = this->lease_id_;
      root["generation"] = this->active_generation_;
    });
    this->socket_.send_probe(std::move(header), std::move(snippet), this->next_capture_);
  }
#endif
  std::lock_guard<std::mutex> lock(this->claim_buf_mu_);
  // Keep the ES7210/I2S startup pop out of both the stream and VAD.
  this->capture_discard_bytes_ = is_follow_up ? FOLLOW_UP_DISCARD_BYTES : 0;
  if (!is_follow_up) {
    this->claim_buf_active_.store(false, std::memory_order_release);
    const size_t size = std::exchange(this->claim_buf_valid_, 0);
    const size_t write = std::exchange(this->claim_buf_write_, 0);
    if (size != 0) {
      // Linearize the full ring in place and keep the PSRAM allocation for the next claim.
      AudioBytes backlog = std::move(this->claim_buf_);
      auto *pcm = backlog.get();
      if (size == CLAIM_BUF_CAPACITY && write != 0) {
        std::rotate(pcm, pcm + write, pcm + size);
      }
      for (size_t offset = 0; offset < size;) {
        const size_t chunk = std::min(WINDOW_BYTES, size - offset);
        if (!this->socket_.push_audio(this->next_capture_, pcm + offset, chunk)) {
          this->vad_.store(Vad::OVERFLOW);
          break;
        }
        // A long decision can buffer both the initial pause and the start of speech.
        this->observe_audio_(pcm + offset, chunk, this->next_capture_, offset + chunk == size);
        offset += chunk;
      }
      this->claim_buf_ = std::move(backlog);
    }
  }
  this->capture_.store(this->next_capture_);
}

uint32_t ProximityWake::stop_capture_() {
  uint32_t capture;
  {
    std::lock_guard<std::mutex> lock(this->claim_buf_mu_);
    capture = this->capture_.exchange(0);
  }
  if (capture != 0) {
    this->microphone_->stop();
  }
  return capture;
}

void ProximityWake::finish_capture_(bool wake_only) {
  const auto capture = this->stop_capture_();
  ESP_LOGI(TAG, "Capture finished (wake_only=%d follow_up=%d floor=%.1f peak=%.1f)",
           wake_only ? 1 : 0, this->capture_is_follow_up_.load(std::memory_order_relaxed) ? 1 : 0,
           this->published_noise_.load(std::memory_order_relaxed),
           this->published_capture_peak_.load(std::memory_order_relaxed));
  this->phase_ = Phase::PROCESSING;
  this->playback_queued_at_ = 0;
  bool local_ack = false;
  bool local_thinking = false;
  // Unverified candidate wakes that yield no speech close silently without wake_ack audio.
  // Stage-2 verified candidates acknowledge normally so a pause after the wake word still works.
  const bool silent_ack = wake_only && this->claim_is_candidate_ && !this->claim_verified_;
  if (wake_only && !silent_ack) {
    const size_t before = this->playback_.size();
    this->queue_local_cue_("wake_ack", this->active_generation_);
    local_ack = this->playback_.size() > before;
  } else if (!wake_only) {
    // Signal end-of-recording immediately with the local Flash thinking earcon.
    const size_t before = this->playback_.size();
    this->queue_local_cue_("thinking", this->active_generation_);
    local_thinking = this->playback_.size() > before;
  }
  if (this->send_("audio_end", [&](JsonObject root) {
        root["turn_id"] = this->turn_id_;
        root["language"] = this->language_;
        if (wake_only) {
          root["wake_only"] = true;
        }
        if (local_ack) {
          root["local_ack_played"] = true;
        }
        if (local_thinking) {
          root["local_thinking_played"] = true;
        }
        if (silent_ack) {
          root["silent_ack"] = true;
        }
      }, wake_only ? 0 : capture)) {
    this->capture_end_.trigger();
  } else {
    this->fail_turn_("audio_end_failed");
  }
}

void ProximityWake::feed_audio(const uint8_t *data, size_t size) {
  if (!this->socket_started_) {
    return;
  }
  size &= ~size_t(1);
  if (size == 0) {
    return;
  }
#ifdef USE_PROXIMITY_WAKE_PROBE
  this->wake_probe_.feed(data, size);
#endif
  std::lock_guard<std::mutex> lock(this->claim_buf_mu_);
  const auto capture = this->capture_.load();
  if (capture == 0 && this->claim_buf_active_.load(std::memory_order_acquire) && this->claim_buf_) {
    const size_t count = std::min(size, CLAIM_BUF_CAPACITY);
    const auto *latest = data + (size - count);
    const size_t contiguous = std::min(count, CLAIM_BUF_CAPACITY - this->claim_buf_write_);
    auto *pcm = this->claim_buf_.get();
    memcpy(pcm + this->claim_buf_write_, latest, contiguous);
    if (contiguous != count) {
      memcpy(pcm, latest + contiguous, count - contiguous);
    }
    this->claim_buf_write_ = (this->claim_buf_write_ + count) % CLAIM_BUF_CAPACITY;
    this->claim_buf_valid_ = std::min(CLAIM_BUF_CAPACITY, this->claim_buf_valid_ + count);
  }
  if (capture != 0) {
    const auto vad = this->vad_.load(std::memory_order_relaxed);
    if (vad == Vad::END || vad == Vad::WAKE_ONLY || vad == Vad::NO_SPEECH || vad == Vad::OVERFLOW) {
      return;
    }
    const size_t drop = std::min(size, this->capture_discard_bytes_);
    this->capture_discard_bytes_ -= drop;
    data += drop;
    size -= drop;
    if (size == 0) {
      return;
    }
    if (!this->socket_.push_audio(capture, data, size)) {
      this->vad_.store(Vad::OVERFLOW);
      return;
    }
  }
  this->observe_audio_(data, size, capture);
}

void ProximityWake::observe_audio_(const uint8_t *data, size_t size, uint32_t capture, bool allow_wake_only) {
  if (capture != this->observed_capture_) {
    this->observed_capture_ = capture;
    this->sample_squares_ = 0.0f;
    this->sample_count_ = 0;
    this->capture_windows_ = 0;
    this->onset_windows_ = 0;
    this->speech_windows_ = 0;
    this->quiet_windows_ = 0;
    this->keep_run_ = 0;
    this->heard_speech_ = false;

    this->capture_peak_dbfs_ = -90.0f;
    this->published_capture_peak_.store(-90.0f, std::memory_order_relaxed);
    if (capture == 0) this->reset_recent_peak_();
  }

  for (size_t i = 0; i < size; i += 2) {
    const float sample = this->vad_bp_.process(static_cast<float>(static_cast<int16_t>(le16(data + i))));
    this->sample_squares_ += sample * sample;
    if (++this->sample_count_ != WINDOW_SAMPLES) {
      continue;
    }
    const float energy = this->sample_squares_ / (WINDOW_SAMPLES * 32768.0f * 32768.0f);
    const float dbfs = 10.0f * log10f(std::max(energy, 1e-9f));
    this->sample_squares_ = 0.0f;

    this->sample_count_ = 0;
    if (capture == 0) {
      // Fast attack retains the wake syllable; a slow upward floor rejects it.
      const float rate = dbfs < this->noise_floor_ ? 0.025f : 0.002f;
      this->noise_floor_ += rate * (dbfs - this->noise_floor_);
      this->speech_rms_ += (dbfs > this->speech_rms_ ? 0.55f : 0.06f) * (dbfs - this->speech_rms_);
      this->published_noise_.store(this->noise_floor_, std::memory_order_relaxed);
      this->published_rms_.store(this->speech_rms_, std::memory_order_relaxed);
      this->push_recent_peak_(dbfs);
      continue;
    }

    ++this->capture_windows_;
    if (dbfs > this->capture_peak_dbfs_) {
      this->capture_peak_dbfs_ = dbfs;
      this->published_capture_peak_.store(dbfs, std::memory_order_relaxed);
    }
    const bool is_follow_up = this->capture_is_follow_up_.load(std::memory_order_relaxed);
    const unsigned base_end_windows = this->end_silence_windows_.load(std::memory_order_relaxed);
    const unsigned start_silence_windows = this->start_silence_windows_.load(std::memory_order_relaxed);
    const unsigned guard_windows = is_follow_up ? 0 : WAKE_TAIL_GUARD_WINDOWS;
    const auto policy = command_vad(this->capture_gentle_vad_.load(std::memory_order_relaxed));
    const float clamped_floor = std::max(this->noise_floor_, policy.min_floor_clamp);
    const float onset_threshold = std::max(clamped_floor + policy.onset_margin, policy.min_floor_clamp + 6.0f);
    float keep_alive_threshold = std::max(clamped_floor + policy.keep_margin, policy.min_floor_clamp + 4.0f);
    if (this->heard_speech_) {
      const float peak_rel = std::min(this->capture_peak_dbfs_ - policy.peak_drop_db, policy.peak_floor_cap);
      keep_alive_threshold = std::max(keep_alive_threshold, peak_rel);
      // Gently track rising room floor when clearly below the active speaker tail.
      if (dbfs < keep_alive_threshold - 2.0f && dbfs > policy.min_floor_clamp) {
        this->noise_floor_ += 0.006f * (dbfs - this->noise_floor_);
      }
    }
    if (!this->heard_speech_) {
      // Ignore the wake-word tail before latching speech onset.
      if (this->capture_windows_ > guard_windows && dbfs >= onset_threshold) {
        if (++this->onset_windows_ >= policy.onset_windows) {
          this->heard_speech_ = true;
          this->speech_windows_ = this->onset_windows_;
          this->quiet_windows_ = this->keep_run_ = 0;
        }
      } else {
        this->onset_windows_ = 0;
      }
    } else {
      // Require sustained syllable energy (60 ms normal / 40 ms gentle) to reset silence.
      if (dbfs >= keep_alive_threshold) {
        ++this->speech_windows_;
        if (++this->keep_run_ >= policy.keep_run_windows) {
          this->quiet_windows_ = 0;
        } else {
          ++this->quiet_windows_;
        }
      } else {
        this->keep_run_ = 0;
        ++this->quiet_windows_;
      }
    }

    const unsigned eff_end = policy.effective_end_windows(base_end_windows, this->capture_windows_, this->speech_windows_);
    Vad vad = this->heard_speech_ ? Vad::SPEECH : Vad::QUIET;
    if (this->heard_speech_ && (this->quiet_windows_ >= eff_end ||
                                this->capture_windows_ >= MAX_CAPTURE_WINDOWS)) {
      vad = Vad::END;
    } else if (!this->heard_speech_) {
      const bool voice_hovering = this->onset_windows_ > 0 || dbfs >= keep_alive_threshold;
      if (allow_wake_only && !is_follow_up && this->capture_windows_ >= policy.wake_pause &&
          (!voice_hovering || this->capture_windows_ >= policy.wake_pause_max)) {
        vad = Vad::WAKE_ONLY;
      } else if (is_follow_up && this->capture_windows_ >= start_silence_windows) {
        vad = Vad::NO_SPEECH;
      }
    }
    this->vad_.store(vad);
    if (vad == Vad::END || vad == Vad::WAKE_ONLY || vad == Vad::NO_SPEECH) {
      return;
    }
  }
}

void ProximityWake::handle_message_(JsonObject root) {
  const std::string_view type = root["type"] | "";
  const uint32_t generation = root["generation"] | 0U;
  if (type == "hello_ack") {
    if (this->node_id_ != (root["node_id"] | "")) {
      this->socket_.restart();
      return;
    }
    this->group_generation_ = generation;
    this->hello_acked_ = true;
    this->ready_.trigger();
    return;
  }
  if (!this->ws_connected()) {
    return;
  }
  if (type == "announce_start" || type == "announce_audio" || type == "announce_end") {
    this->handle_announce_message_(type, root);
    return;
  }
  this->expire_lease_(millis());
  if (type == "wake_need_probe") {
    if (this->phase_ != Phase::CLAIMING || (root["claim_id"] | 0U) != this->claim_id_) {
      return;
    }
    this->claim_sent_at_ = millis();
#ifdef USE_PROXIMITY_WAKE_PROBE
    if (this->send_claim_probe_()) {
      return;
    }
#endif
    if (!this->send_("wake_claim", [this](JsonObject root) {
          this->set_claim_fields_(root);
          root["probe_unavailable"] = true;
        })) {
      this->fail_turn_("wake_probe_reply_failed");
    }
    return;
  }
  if (type == "wake_grant" || type == "wake_yield") {
    if (this->phase_ != Phase::CLAIMING || (root["claim_id"] | 0U) != this->claim_id_) {
      return;
    }
    if (type == "wake_yield") {
      ESP_LOGD(TAG, "Wake yielded: %s", root["reason"] | "unspecified");
      this->clear_turn_();
      this->wake_yield_.trigger();
      return;
    }
    const char *lease = root["lease_id"] | "";
    if (*lease == '\0' || generation == 0 || generation < this->group_generation_) {
      this->fail_turn_("invalid_wake_grant");
      return;
    }
    this->group_generation_ = generation;
    this->active_generation_ = generation;
    this->lease_id_ = lease;
    this->claim_verified_ = root["verified"].is<bool>() && root["verified"].as<bool>();
    if (this->renew_lease_(this->claim_sent_at_, root["ttl_ms"] | this->lease_ttl_ms_)) {
      this->start_capture_(root["turn_id"] | "", false, root["vad_silence_ms"] | 1100U,
                           root["wake_probe"].is<bool>() && root["wake_probe"].as<bool>());
    }
    return;
  }
  if (type == "generation_update") {
    if (generation > this->group_generation_) {
      this->group_generation_ = generation;
      if (this->active_generation_ != 0 && generation != this->active_generation_) {
        this->clear_turn_();
        this->wake_yield_.trigger();
      }
    }
    return;
  }
  if (type == "error") {
    const char *turn = root["turn_id"] | "";
    if ((*turn != '\0' && this->turn_id_ != turn) ||
        (!root["generation"].isNull() && generation != this->active_generation_)) {
      return;
    }
    if (this->is_active()) {
      const char *code = root["code"] | "hub_error";
      if (this->phase_ == Phase::PROCESSING && !this->played_reply_ && !this->turn_done_ &&
          strcmp(code, "empty_transcript") != 0) {
        const size_t before = this->playback_.size();
        this->queue_local_cue_("turn_error", this->active_generation_);
        if (this->playback_.size() > before) {
          this->turn_done_ = true;
          this->continue_conversation_ = false;
          ESP_LOGW(TAG, "Hub turn error (%s); playing local turn_error cue", code);
          return;
        }
      }
      this->fail_turn_(root["code"] | "hub_error");
    } else {
      ESP_LOGW(TAG, "Hub error: %s", root["code"] | "unspecified");
    }
    return;
  }
  if (this->active_generation_ == 0 || generation != this->active_generation_) {
    return;
  }
  if (type == "heartbeat_ack") {
    const uint32_t req_id = root["req_id"] | uint32_t{0};
    if (req_id != 0 && this->lease_id_ == (root["lease_id"] | "") && root["ttl_ms"].is<uint32_t>()) {
      for (auto &hb : this->pending_heartbeats_) {
        if (hb.req_id == req_id) {
          const uint32_t sent_at = hb.sent_at;
          hb = {};
          this->renew_lease_(sent_at, root["ttl_ms"].as<uint32_t>());
          break;
        }
      }
    }
    return;
  }
  if (type == "follow_up_ack") {
    if (this->phase_ == Phase::FOLLOW_UP_PENDING && this->lease_id_ == (root["lease_id"] | "") &&
        this->hub_conversation_id_ == (root["hub_conversation_id"] | "")) {
      if (this->renew_lease_(this->follow_up_sent_at_, root["ttl_ms"] | this->lease_ttl_ms_)) {
        this->start_capture_(root["turn_id"] | "", true, root["vad_silence_ms"] | 1100U, false,
                             root["follow_up_wait_ms"] | 0U);
      }
    }
    return;
  }
  if (type == "stop_capture") {
    if (this->phase_ == Phase::CAPTURING && this->turn_id_ == (root["turn_id"] | "")) {
      ESP_LOGI(TAG, "Hub endpoint stop_capture (%s)", root["reason"] | "hub");
      this->finish_capture_(false);
    }
    return;
  }
  if (this->phase_ != Phase::PROCESSING || this->turn_id_ != (root["turn_id"] | "")) {
    return;
  }
  if (type == "audio_frame" && !this->turn_done_) {
    this->queue_playback_(root, generation);
  } else if (type == "local_cue" && !this->turn_done_) {
    this->queue_local_cue_(root["cue"] | "", generation);
  } else if (type == "turn_done") {
    this->turn_done_ = true;
    this->silent_done_ = root["silent"] | false;
    this->hub_conversation_id_ = root["hub_conversation_id"] | "";
    this->continue_conversation_ = (root["continue_conversation"] | false) && !this->hub_conversation_id_.empty();
    if (!this->continue_conversation_ && this->playback_.empty() && !this->playback_open_ &&
        (this->silent_done_ || !this->played_audio_)) {
      this->clear_turn_();
      this->turn_idle_.trigger();
    }
  }
}

void ProximityWake::queue_playback_(JsonObject root, uint32_t generation) {
  const char *encoded = root["audio_b64"] | "";
  const size_t encoded_size = strlen(encoded);
  const size_t capacity = (encoded_size / 4) * 3;
  if (strcmp(root["format"] | "", "wav") != 0 || (root["sample_rate"] | 0U) != 16000 ||
      capacity == 0 || capacity > MAX_PLAYBACK_BYTES - this->playback_bytes_ ||
      this->playback_.size() >= MAX_PLAYBACK_CHUNKS) {
    this->finish_playback_result_("failed");
    return;
  }
  AudioBytes wave(static_cast<uint8_t *>(heap_caps_malloc(capacity, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT)));
  size_t decoded = 0;
  size_t begin = 0;
  size_t end = 0;
  if (!wave || mbedtls_base64_decode(wave.get(), capacity, &decoded,
                                     reinterpret_cast<const uint8_t *>(encoded), encoded_size) != 0 ||
      !pcm_bounds(wave.get(), decoded, begin, end)) {
    this->finish_playback_result_("failed");
    return;
  }
  const bool is_placeholder = strcmp(root["kind"] | "", "placeholder") == 0;
  if (!is_placeholder) {
    // Drop unstarted queued placeholders while letting any already-started cue finish cleanly.
    for (auto it = this->playback_.begin(); it != this->playback_.end();) {
      if (it->is_placeholder && it->offset == 0) {
        this->playback_bytes_ -= it->capacity;
        it = this->playback_.erase(it);
      } else {
        ++it;
      }
    }
  }
  if (this->playback_.empty() && this->playback_queued_at_ == 0) {
    this->playback_queued_at_ = millis();
  }
  this->playback_bytes_ += capacity;
  const uint8_t *raw_ptr = wave.get();
  this->playback_.push_back(PlaybackChunk{std::move(wave), raw_ptr, begin, end, capacity, generation, is_placeholder});
}

void ProximityWake::queue_local_cue_(std::string_view cue_name, uint32_t generation) {
  for (const auto &cue : this->local_cues_) {
    if (cue.name == cue_name) {
      if (this->playback_.size() >= MAX_PLAYBACK_CHUNKS) {
        this->finish_playback_result_("failed");
        return;
      }
      if (this->playback_.empty() && this->playback_queued_at_ == 0) {
        this->playback_queued_at_ = millis();
      }
      const bool is_placeholder = cue_name != "wake_ack" && cue_name != "turn_error" && cue_name != "announce";
      if (is_placeholder &&
          (this->played_reply_ || this->turn_done_ ||
           std::any_of(this->playback_.begin(), this->playback_.end(),
                       [](const PlaybackChunk &c) { return !c.is_placeholder; }))) {
        return;
      }
      this->playback_.push_back(PlaybackChunk{nullptr, cue.pcm, 0, cue.size, 0, generation, is_placeholder});
      return;
    }
  }
  ESP_LOGW(TAG, "Unknown local_cue requested: %.*s", static_cast<int>(cue_name.size()), cue_name.data());
}

void ProximityWake::pump_playback_() {
  while (!this->playback_.empty()) {
    auto &chunk = this->playback_.front();
    if (chunk.generation != this->active_generation_) {
      this->playback_bytes_ -= chunk.capacity;
      this->playback_.pop_front();
      continue;
    }
    if (!this->full_duplex_ && !this->microphone_->is_stopped()) {
      return;
    }
    const uint32_t now = millis();
    if (this->expire_lease_(now)) {
      return;
    }
    if (!this->playback_open_) {
      // Pre-buffer up to 2 chunks (or 200ms) for streamed network audio; local Flash
      // cues are already complete in memory so start DMA immediately.
      if (!this->turn_done_ && chunk.owned != nullptr && this->playback_.size() < 2 &&
          this->playback_queued_at_ != 0 && now - this->playback_queued_at_ < 200) {
        return;
      }
      this->playback_open_ = true;
      this->playback_started_at_ = now;
      this->speaker_->set_audio_stream_info(audio::AudioStreamInfo(16, 1, 16000));
      this->speaker_->start();
      this->playback_start_.trigger();
      return;
    }
    if (!this->speaker_->is_running() || this->speaker_->get_pause_state()) {
      if (now - this->playback_started_at_ > 2500) {
        this->finish_playback_result_("failed");
      } else if (this->speaker_->is_stopped()) {
        this->speaker_->start();
      }
      return;
    }
    // Copy only as much as DMA can currently consume, after checking the lease
    // at the sink as well as on receipt. Never wait on the ESPHome main loop.
    const size_t written = this->speaker_->play(chunk.data + chunk.offset, chunk.end - chunk.offset, 0);
    chunk.offset += written;
    if (written != 0) {
      this->played_audio_ = true;
      if (!chunk.is_placeholder) {
        this->played_reply_ = true;
      }
      if (this->phase_ == Phase::ANNOUNCING) {
        this->announce_last_activity_ms_ = now;
      }
    }
    if (chunk.offset != chunk.end) {
      return;
    }
    this->playback_bytes_ -= chunk.capacity;
    this->playback_.pop_front();
  }
  if (this->expire_lease_(millis())) {
    return;
  }
  if (!this->turn_done_) {
    return;
  }
  if (!this->speaker_->is_stopped()) {
    if (!this->draining_) {
      this->speaker_->finish();
      this->draining_ = true;
    }
    return;
  }
  if (this->silent_done_ && !this->continue_conversation_) {
    // Hub already closed and released the lease on silent dismissal; do not emit playback_ack.
    this->clear_turn_();
    this->turn_idle_.trigger();
    return;
  }
  this->finish_playback_result_(this->played_audio_ && this->draining_ ? "confirmed_completed" : "failed");
}

void ProximityWake::finish_playback_result_(const char *status) {
  if (this->phase_ == Phase::ANNOUNCING) {
    this->finish_announce_(status);
  } else {
    this->on_playback_done(status);
  }
}

void ProximityWake::stop_playback_() {
  this->playback_.clear();
  this->playback_bytes_ = 0;
  this->playback_queued_at_ = 0;
  this->turn_done_ = false;
  this->silent_done_ = false;
  this->continue_conversation_ = false;
  this->played_audio_ = false;
  this->played_reply_ = false;
  this->draining_ = false;
  if (this->saved_volume_valid_ && this->speaker_ != nullptr) {
    this->speaker_->set_volume(this->saved_volume_);
    this->saved_volume_valid_ = false;
  }
  if (this->playback_open_) {
    this->playback_open_ = false;
    this->speaker_->stop();
    this->playback_stop_.trigger();
  }
}

void ProximityWake::on_playback_done(const char *status) {
  if (this->phase_ != Phase::PROCESSING) {
    return;
  }
  const bool sent = this->ws_connected() && this->send_("playback_ack", [&](JsonObject root) {
    root["turn_id"] = this->turn_id_;
    root["lease_id"] = this->lease_id_;
    root["status"] = status;
    root["generation"] = this->active_generation_;
    root["lease_generation"] = this->active_generation_;
  });
  if (sent && strcmp(status, "confirmed_completed") == 0 && this->continue_conversation_) {
    this->phase_ = Phase::FOLLOW_UP_ARMED;
    this->stop_playback_();
  } else if (!this->turn_done_) {
    this->on_cancel("playback_failed");
  } else {
    this->clear_turn_();
  }
  this->turn_idle_.trigger();
}

void ProximityWake::loop() {
  const uint32_t connection = this->socket_.connection();
  if (this->connection_ != connection) {
    const bool was_active = this->is_active();
    this->connection_ = connection;
    this->hello_acked_ = false;
    this->group_generation_ = 0;
    this->clear_turn_();
    if (was_active) {
      this->wake_yield_.trigger();
    }
    if ((connection & 1U) != 0) {
      this->send_("hello", [&](JsonObject root) {
        root["node_id"] = this->node_id_;
        if (!this->board_model_.empty()) {
          root["board"] = this->board_model_;
        }
        root["firmware_version"] = this->firmware_version_;
        if (!this->local_cues_.empty()) {
          auto arr = root["local_cues"].to<JsonArray>();
          for (const auto &cue : this->local_cues_) {
            arr.add(cue.name);
          }
        }
      });
    }
  }
  if (this->expire_lease_(millis())) {
    return;
  }

  AudioBytes message;
  size_t size;
  unsigned handled = 0;
  while (this->socket_.receive(message, size, connection)) {
    if (this->socket_.connection() != connection) {
      return;
    }
    if (!json::parse_json(message.get(), size, [&](JsonObject root) {
          this->handle_message_(root);
          return true;
        })) {
      this->socket_.restart();
      return;
    }
    // Interleave DMA speaker pumping with RX decoding so burst audio frames never starve I2S.
    if (this->phase_ == Phase::PROCESSING || this->phase_ == Phase::ANNOUNCING) {
      this->pump_playback_();
      if (this->playback_open_ && ++handled >= 2) {
        break;
      }
    }
  }
  if (this->socket_.connection() != connection || !this->is_active()) {
    return;
  }
  const uint32_t now = millis();
  if (this->expire_lease_(now)) {
    return;
  }
  if ((this->phase_ == Phase::CLAIMING && now - this->claim_sent_at_ > DECISION_TIMEOUT_MS) ||
      (this->phase_ == Phase::FOLLOW_UP_PENDING && now - this->follow_up_sent_at_ > DECISION_TIMEOUT_MS)) {
    this->fail_turn_("decision_timeout");
    return;
  }
  if (!this->lease_id_.empty() && static_cast<int32_t>(now - this->heartbeat_due_at_) >= 0) {
    if (++this->heartbeat_seq_ == 0) {
      ++this->heartbeat_seq_;
    }
    const uint32_t req_id = this->heartbeat_seq_;
    this->heartbeat_due_at_ = now + this->heartbeat_interval_;
    auto &slot = this->pending_heartbeats_[req_id % MAX_PENDING_HEARTBEATS];
    slot = PendingHeartbeat{req_id, now};
    if (!this->send_("heartbeat", [&](JsonObject root) {
          root["lease_id"] = this->lease_id_;
          root["req_id"] = req_id;
        })) {
      slot = {};
    }
  }
  if (this->phase_ == Phase::CAPTURING) {
    const auto vad = this->vad_.load();
    if (vad == Vad::OVERFLOW || vad == Vad::NO_SPEECH || now - this->capture_started_at_ > CAPTURE_TIMEOUT_MS) {
      this->fail_turn_(vad == Vad::OVERFLOW ? "audio_overflow" : "capture_timeout");
    } else if (vad == Vad::WAKE_ONLY) {
      this->finish_capture_(true);
    } else if (vad == Vad::END) {
      this->finish_capture_(false);
    }
  } else if (this->phase_ == Phase::PROCESSING) {
    this->pump_playback_();
  } else if (this->phase_ == Phase::ANNOUNCING) {
    this->pump_playback_();
    this->check_announce_timeout_(millis());
  }

}

}  // namespace esphome::proximity_wake

#endif
