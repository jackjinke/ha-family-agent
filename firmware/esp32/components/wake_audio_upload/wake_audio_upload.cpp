#include "wake_audio_upload.h"

#include <algorithm>
#include <cstdio>
#include <cstring>

#include "esp_heap_caps.h"
#include "esp_http_client.h"
#include "esp_random.h"
#ifdef CONFIG_MBEDTLS_CERTIFICATE_BUNDLE
#include "esp_crt_bundle.h"
#endif

#include "esphome/core/application.h"
#include "esphome/core/hal.h"
#include "esphome/core/log.h"
#include "esphome/core/version.h"

namespace esphome::wake_audio_upload {

static const char *const TAG = "wake_audio_upload";
static constexpr size_t HTTP_WRITE_CHUNK = 4096;

static void write_le16(uint8_t *dst, uint16_t v) {
  dst[0] = v & 0xFF;
  dst[1] = (v >> 8) & 0xFF;
}

static void write_le32(uint8_t *dst, uint32_t v) {
  dst[0] = v & 0xFF;
  dst[1] = (v >> 8) & 0xFF;
  dst[2] = (v >> 16) & 0xFF;
  dst[3] = (v >> 24) & 0xFF;
}

void WakeAudioUpload::setup() {
  this->boot_session_ = esp_random();
  this->bytes_per_ms_ = (this->sample_rate_ * 2) / 1000;
  this->pre_roll_bytes_ = static_cast<size_t>(this->pre_roll_ms_) * this->bytes_per_ms_;
  this->tail_bytes_ = static_cast<size_t>(this->tail_ms_) * this->bytes_per_ms_;
  this->near_miss_pre_roll_bytes_ =
      static_cast<size_t>(this->near_miss_pre_roll_ms_) * this->bytes_per_ms_;
  this->near_miss_holdoff_bytes_ =
      static_cast<size_t>(this->near_miss_holdoff_ms_) * this->bytes_per_ms_;
  this->ring_capacity_ = std::max(
      this->pre_roll_bytes_ + this->tail_bytes_,
      this->near_miss_pre_roll_bytes_ + this->near_miss_holdoff_bytes_);
  const bool url_valid =
      this->url_.rfind("http://", 0) == 0 || this->url_.rfind("https://", 0) == 0;
  const bool has_auth = !this->token_.empty() ||
                        (this->client_cert_ != nullptr && this->client_key_ != nullptr);
  if (!url_valid || !has_auth) {
    this->configured_ = false;
    ESP_LOGI(TAG, "Inactive: collector URL or credentials (mTLS/token) not configured");
    return;
  }

  this->ring_buf_ = static_cast<uint8_t *>(
      heap_caps_malloc(this->ring_capacity_, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT));
  this->snap_bufs_[0] = static_cast<uint8_t *>(
      heap_caps_malloc(this->ring_capacity_, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT));
  if (this->ring_buf_ == nullptr || this->snap_bufs_[0] == nullptr) {
    ESP_LOGE(TAG, "Failed to allocate %u bytes x2 in PSRAM",
             static_cast<unsigned>(this->ring_capacity_));
    if (this->ring_buf_ != nullptr) {
      heap_caps_free(this->ring_buf_);
      this->ring_buf_ = nullptr;
    }
    if (this->snap_bufs_[0] != nullptr) {
      heap_caps_free(this->snap_bufs_[0]);
      this->snap_bufs_[0] = nullptr;
    }
    this->mark_failed();
    return;
  }
  memset(this->ring_buf_, 0, this->ring_capacity_);
  memset(this->snap_bufs_[0], 0, this->ring_capacity_);

  int snap_slots = 1;
  this->snap_bufs_[1] = static_cast<uint8_t *>(
      heap_caps_malloc(this->ring_capacity_, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT));
  if (this->snap_bufs_[1] != nullptr) {
    memset(this->snap_bufs_[1], 0, this->ring_capacity_);
    snap_slots = SnapshotQueue::kMaxSlots;
  } else {
    ESP_LOGW(TAG, "Second snapshot slot unavailable (%u B PSRAM); falling back to 1 slot",
             static_cast<unsigned>(this->ring_capacity_));
  }
  this->snap_queue_.reset_slots(snap_slots);

  this->upload_sem_ = xSemaphoreCreateBinary();
  if (this->upload_sem_ == nullptr) {
    ESP_LOGE(TAG, "Failed to create upload semaphore");
    this->mark_failed();
    return;
  }

  BaseType_t ok = xTaskCreate(
      &WakeAudioUpload::upload_task_entry_,
      "wake_upload",
      8192,
      this,
      tskIDLE_PRIORITY + 1,
      &this->upload_task_);
  if (ok != pdPASS) {
    ESP_LOGE(TAG, "Failed to start wake_upload worker task");
    this->mark_failed();
    return;
  }

  this->configured_ = true;
}

void WakeAudioUpload::dump_config() {
  ESP_LOGCONFIG(TAG, "Wake Audio Upload:");
  ESP_LOGCONFIG(TAG, "  Configured: %s", YESNO(this->configured_));
  ESP_LOGCONFIG(TAG, "  Enabled: %s (near-miss: %s)", YESNO(this->enabled_),
                YESNO(this->near_miss_enabled_));
  if (this->configured_) {
    ESP_LOGCONFIG(TAG, "  URL: %s", this->url_.c_str());
    ESP_LOGCONFIG(TAG, "  Device ID: %s", this->device_id_.c_str());
    ESP_LOGCONFIG(TAG, "  Window: %u ms pre-roll + %u ms tail (%u KiB x%d PSRAM)",
                  static_cast<unsigned>(this->pre_roll_ms_),
                  static_cast<unsigned>(this->tail_ms_),
                  static_cast<unsigned>(this->ring_capacity_ / 1024),
                  1 + this->snap_queue_.slot_count());
    ESP_LOGCONFIG(TAG, "  Near-miss: %u ms pre + %u ms holdoff, %u ms cooldown",
                  static_cast<unsigned>(this->near_miss_pre_roll_ms_),
                  static_cast<unsigned>(this->near_miss_holdoff_ms_),
                  static_cast<unsigned>(this->near_miss_cooldown_ms_));
  }
}

void WakeAudioUpload::set_enabled(bool enabled) {
  {
    std::lock_guard<std::mutex> lock(this->ring_mutex_);
    this->enabled_ = enabled;
    if (!enabled) {
      this->near_miss_pending_ = false;
    }
  }
  if (!enabled) {
    this->discard_snapshot_();
    this->reset_ring(false, true);
  }
}

void WakeAudioUpload::set_suspended(bool suspended) {
  if (this->suspended_.exchange(suspended) == suspended || !suspended) {
    return;
  }
  this->reset_ring(false, true);
  this->discard_snapshot_();
}

void WakeAudioUpload::discard_snapshot_() {
  std::lock_guard<std::mutex> lock(this->snap_mutex_);
  this->upload_epoch_.store(this->snap_queue_.discard());
}

void WakeAudioUpload::set_near_miss_enabled(bool enabled) {
  std::lock_guard<std::mutex> lock(this->ring_mutex_);
  this->near_miss_enabled_ = enabled;
  if (!enabled) {
    this->near_miss_pending_ = false;
  }
}

void WakeAudioUpload::feed_audio(const uint8_t *data, size_t len) {
  if (!this->configured_ || data == nullptr || len == 0) {
    return;
  }
  // Keep 16-bit sample alignment.
  len &= ~static_cast<size_t>(1);
  if (len == 0) {
    return;
  }

  std::lock_guard<std::mutex> lock(this->ring_mutex_);
  if (!this->enabled_ || this->suspended_ || this->ring_buf_ == nullptr) {
    return;
  }

  if (len >= this->ring_capacity_) {
    const uint8_t *tail_ptr = data + (len - this->ring_capacity_);
    memcpy(this->ring_buf_, tail_ptr, this->ring_capacity_);
    this->ring_write_pos_ = 0;
    this->ring_valid_bytes_ = this->ring_capacity_;
  } else {
    const size_t first = std::min(len, this->ring_capacity_ - this->ring_write_pos_);
    memcpy(this->ring_buf_ + this->ring_write_pos_, data, first);
    const size_t rem = len - first;
    if (rem > 0) {
      memcpy(this->ring_buf_, data + first, rem);
    }
    this->ring_write_pos_ = (this->ring_write_pos_ + len) % this->ring_capacity_;
    this->ring_valid_bytes_ = std::min(this->ring_capacity_, this->ring_valid_bytes_ + len);
  }

  if (this->tail_active_) {
    const size_t take = std::min(len, this->tail_remaining_bytes_);
    this->tail_remaining_bytes_ -= take;
    this->tail_bytes_captured_ += take;
    if (this->tail_remaining_bytes_ == 0) {
      this->freeze_snapshot_locked_();
    }
  } else if (this->near_miss_pending_) {
    this->near_miss_tail_captured_ =
        std::min(this->near_miss_holdoff_bytes_, this->near_miss_tail_captured_ + len);
  }
}

void WakeAudioUpload::on_wake_detected(
    const std::string &phrase, float mic_gain_db, uint8_t cutoff_u8) {
  if (!this->configured_) {
    return;
  }
  std::lock_guard<std::mutex> lock(this->ring_mutex_);
  if (!this->enabled_ || this->suspended_ || this->ring_buf_ == nullptr) {
    return;
  }

  // A full wake supersedes any deferred near-miss so we never double-upload,
  // and clears any queued idle flush so an active near-miss finishing mid-turn
  // will not chain-start another upload while Assist is active.
  this->near_miss_pending_ = false;
  {
    std::lock_guard<std::mutex> snap_lock(this->snap_mutex_);
    this->snap_queue_.on_wake_started();
  }

  this->pending_meta_ = WakeSnapshotMeta{};
  this->pending_meta_.trigger_kind = "wake";
  this->pending_meta_.phrase = phrase;
  this->pending_meta_.mic_gain_db = mic_gain_db;
  this->pending_meta_.cutoff_u8 = cutoff_u8;
  this->pending_meta_.boot_session = this->boot_session_;
  this->pending_meta_.trigger_seq = ++this->trigger_seq_;
  this->pending_meta_.uptime_ms = millis();

  this->pre_roll_bytes_at_wake_ = std::min(this->ring_valid_bytes_, this->pre_roll_bytes_);
  this->tail_bytes_captured_ = 0;

  if (this->tail_bytes_ == 0) {
    this->tail_active_ = false;
    this->tail_remaining_bytes_ = 0;
    this->freeze_snapshot_locked_();
  } else {
    this->tail_active_ = true;
    this->tail_remaining_bytes_ = this->tail_bytes_;
    this->tail_deadline_ms_ = millis() + this->tail_ms_ + 250;
  }
}

void WakeAudioUpload::on_near_miss_detected(
    const std::string &phrase, float mic_gain_db, uint8_t cutoff_u8) {
  if (!this->configured_) {
    return;
  }
  std::lock_guard<std::mutex> lock(this->ring_mutex_);
  if (!this->enabled_ || this->suspended_ || !this->near_miss_enabled_ || this->ring_buf_ == nullptr) {
    return;
  }
  if (this->tail_active_ || this->near_miss_pending_) {
    return;
  }
  const uint32_t now = millis();
  if (this->has_near_miss_ && (now - this->last_near_miss_ms_) < this->near_miss_cooldown_ms_) {
    return;
  }

  this->near_miss_meta_ = WakeSnapshotMeta{};
  this->near_miss_meta_.trigger_kind = "near_miss";
  this->near_miss_meta_.phrase = phrase;
  this->near_miss_meta_.mic_gain_db = mic_gain_db;
  this->near_miss_meta_.cutoff_u8 = cutoff_u8;
  this->near_miss_meta_.boot_session = this->boot_session_;
  this->near_miss_meta_.uptime_ms = now;

  this->near_miss_pre_bytes_ = std::min(this->ring_valid_bytes_, this->near_miss_pre_roll_bytes_);
  this->near_miss_tail_captured_ = 0;
  this->near_miss_deadline_ms_ = now + this->near_miss_holdoff_ms_;
  this->near_miss_pending_ = true;
}

void WakeAudioUpload::loop() {
  if (!this->configured_) {
    return;
  }
  bool flush_near_miss = false;
  {
    std::lock_guard<std::mutex> lock(this->ring_mutex_);
    const uint32_t now = millis();
    if (this->tail_active_ && static_cast<int32_t>(now - this->tail_deadline_ms_) >= 0) {
      this->freeze_snapshot_locked_();
    } else if (this->near_miss_pending_ &&
               static_cast<int32_t>(now - this->near_miss_deadline_ms_) >= 0) {
      this->near_miss_pending_ = false;
      this->has_near_miss_ = true;
      this->last_near_miss_ms_ = now;
      this->near_miss_meta_.trigger_seq = ++this->trigger_seq_;
      flush_near_miss = this->freeze_buffer_locked_(
          this->near_miss_pre_bytes_, this->near_miss_tail_captured_, this->near_miss_meta_);
    }
  }
  if (flush_near_miss) {
    this->flush_if_idle();
  }
}

void WakeAudioUpload::reset_ring(bool freeze_pending_tail, bool zero_memory) {
  if (!this->configured_) {
    return;
  }
  std::lock_guard<std::mutex> lock(this->ring_mutex_);
  this->near_miss_pending_ = false;
  if (this->tail_active_) {
    if (freeze_pending_tail) {
      this->freeze_snapshot_locked_();
    } else {
      this->tail_active_ = false;
      this->tail_remaining_bytes_ = 0;
    }
  }
  this->ring_write_pos_ = 0;
  this->ring_valid_bytes_ = 0;
  if (zero_memory && this->ring_buf_ != nullptr) {
    memset(this->ring_buf_, 0, this->ring_capacity_);
  }
}

void WakeAudioUpload::freeze_snapshot_locked_() {
  this->tail_active_ = false;
  this->tail_remaining_bytes_ = 0;
  this->freeze_buffer_locked_(
      this->pre_roll_bytes_at_wake_, this->tail_bytes_captured_, this->pending_meta_);
}

bool WakeAudioUpload::freeze_buffer_locked_(
    size_t pre_bytes, size_t tail_bytes, WakeSnapshotMeta meta) {
  const size_t wanted = std::min(this->ring_valid_bytes_, pre_bytes + tail_bytes);
  if (wanted < this->bytes_per_ms_ * 100) {
    ESP_LOGW(TAG, "Skipping %s snapshot: too few audio bytes (%u)",
             meta.trigger_kind.c_str(), static_cast<unsigned>(wanted));
    return false;
  }

  std::lock_guard<std::mutex> snap_lock(this->snap_mutex_);
  const int slot = this->snap_queue_.acquire_freeze_slot(meta.is_wake());
  if (slot < 0 || this->snap_bufs_[slot] == nullptr) {
    ESP_LOGW(TAG, "No free snapshot slot; dropping %s trigger #%u",
             meta.trigger_kind.c_str(), static_cast<unsigned>(meta.trigger_seq));
    return false;
  }

  // Linearize the most recent `wanted` bytes ending at ring_write_pos_.
  uint8_t *dst = this->snap_bufs_[slot];
  const size_t start = (this->ring_write_pos_ + this->ring_capacity_ - wanted) % this->ring_capacity_;
  const size_t first = std::min(wanted, this->ring_capacity_ - start);
  memcpy(dst, this->ring_buf_ + start, first);
  if (wanted > first) {
    memcpy(dst + first, this->ring_buf_, wanted - first);
  }

  meta.pre_roll_ms = static_cast<uint32_t>(pre_bytes / this->bytes_per_ms_);
  meta.tail_ms = static_cast<uint32_t>(tail_bytes / this->bytes_per_ms_);
  meta.duration_ms = static_cast<uint32_t>(wanted / this->bytes_per_ms_);
  this->snap_queue_.commit_freeze(slot, wanted, std::move(meta));
  const auto &saved = this->snap_queue_.slot(slot).meta;

  ESP_LOGI(TAG, "Frozen %s snapshot #%u in slot %d (%u ms = %u pre + %u tail, %u B)",
           saved.trigger_kind.c_str(),
           static_cast<unsigned>(saved.trigger_seq),
           slot,
           static_cast<unsigned>(saved.duration_ms),
           static_cast<unsigned>(saved.pre_roll_ms),
           static_cast<unsigned>(saved.tail_ms),
           static_cast<unsigned>(wanted));
  return true;
}

void WakeAudioUpload::flush_if_idle() {
  if (!this->configured_ || this->upload_sem_ == nullptr) {
    return;
  }
  bool should_signal = false;
  {
    std::lock_guard<std::mutex> snap_lock(this->snap_mutex_);
    should_signal = this->snap_queue_.request_flush(this->suspended_.load()) >= 0;
  }
  if (should_signal) {
    xSemaphoreGive(this->upload_sem_);
  }
}

void WakeAudioUpload::upload_task_entry_(void *param) {
  static_cast<WakeAudioUpload *>(param)->upload_task_loop_();
}

void WakeAudioUpload::upload_task_loop_() {
  while (true) {
    if (xSemaphoreTake(this->upload_sem_, portMAX_DELAY) != pdTRUE) {
      continue;
    }

    int slot = -1;
    {
      std::lock_guard<std::mutex> snap_lock(this->snap_mutex_);
      slot = this->snap_queue_.active_slot();
    }

    while (slot >= 0) {
      size_t pcm_bytes = 0;
      uint32_t epoch = 0;
      WakeSnapshotMeta meta{};
      const uint8_t *pcm = nullptr;
      {
        std::lock_guard<std::mutex> snap_lock(this->snap_mutex_);
        const auto &active = this->snap_queue_.slot(slot);
        pcm_bytes = active.bytes;
        epoch = active.epoch;
        meta = active.meta;
        pcm = this->snap_bufs_[slot];
      }

      if (pcm_bytes > 0 && pcm != nullptr) {
        this->upload_snapshot_(pcm, pcm_bytes, meta, epoch);
      }

      {
        std::lock_guard<std::mutex> snap_lock(this->snap_mutex_);
        slot = this->snap_queue_.finish_active_and_next(this->suspended_.load());
      }
    }
  }
}

std::string WakeAudioUpload::url_encode_(const std::string &input) {
  static const char hex[] = "0123456789ABCDEF";
  std::string out;
  out.reserve(input.size() * 3);
  for (unsigned char c : input) {
    if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
        c == '-' || c == '_' || c == '.' || c == '~') {
      out.push_back(static_cast<char>(c));
    } else {
      out.push_back('%');
      out.push_back(hex[c >> 4]);
      out.push_back(hex[c & 0x0F]);
    }
  }
  return out;
}

bool WakeAudioUpload::upload_snapshot_(
    const uint8_t *pcm, size_t pcm_bytes, const WakeSnapshotMeta &meta, uint32_t epoch) {
  if (epoch != this->upload_epoch_) {
    return false;
  }
  const uint32_t data_size = static_cast<uint32_t>(pcm_bytes);
  const uint32_t total_len = 44 + data_size;

  uint8_t wav_hdr[44];
  memcpy(wav_hdr, "RIFF", 4);
  write_le32(wav_hdr + 4, 36 + data_size);
  memcpy(wav_hdr + 8, "WAVE", 4);
  memcpy(wav_hdr + 12, "fmt ", 4);
  write_le32(wav_hdr + 16, 16);  // PCM fmt chunk size
  write_le16(wav_hdr + 20, 1);   // PCM format
  write_le16(wav_hdr + 22, 1);   // Mono
  write_le32(wav_hdr + 24, this->sample_rate_);
  write_le32(wav_hdr + 28, this->sample_rate_ * 2);  // Byte rate
  write_le16(wav_hdr + 32, 2);                       // Block align
  write_le16(wav_hdr + 34, 16);                      // Bits per sample
  memcpy(wav_hdr + 36, "data", 4);
  write_le32(wav_hdr + 40, data_size);

  esp_http_client_config_t cfg{};
  cfg.url = this->url_.c_str();
  cfg.method = HTTP_METHOD_POST;
  cfg.timeout_ms = 8000;
  cfg.buffer_size = 1024;
  cfg.buffer_size_tx = HTTP_WRITE_CHUNK;
  cfg.keep_alive_enable = false;
  cfg.disable_auto_redirect = true;
  cfg.cert_pem = this->ca_certificate_;
  cfg.client_cert_pem = this->client_cert_;
  cfg.client_key_pem = this->client_key_;
#ifdef CONFIG_MBEDTLS_CERTIFICATE_BUNDLE
  if (cfg.cert_pem == nullptr && this->url_.rfind("https://", 0) == 0) {
    cfg.crt_bundle_attach = esp_crt_bundle_attach;
  }
#endif

  esp_http_client_handle_t client = esp_http_client_init(&cfg);
  if (client == nullptr) {
    ESP_LOGW(TAG, "esp_http_client_init failed");
    return false;
  }

  const std::string auth = "Bearer " + this->token_;
  const std::string encoded_phrase = url_encode_(meta.phrase);
  const std::string fw_version = this->firmware_version_.empty()
                                     ? std::string(ESPHOME_VERSION)
                                     : this->firmware_version_;

  char buf[48];
  if (!this->token_.empty()) {
    esp_http_client_set_header(client, "Authorization", auth.c_str());
  }

  esp_http_client_set_header(client, "Content-Type", "audio/wav");
  esp_http_client_set_header(client, "X-Device-Id", this->device_id_.c_str());
  if (!this->board_model_.empty()) {
    esp_http_client_set_header(client, "X-Board-Model", this->board_model_.c_str());
  }
  esp_http_client_set_header(client, "X-Trigger-Kind", meta.trigger_kind.c_str());
  esp_http_client_set_header(client, "X-Wake-Word", encoded_phrase.c_str());
  esp_http_client_set_header(client, "X-Firmware-Version", fw_version.c_str());
  snprintf(buf, sizeof(buf), "%.1f", meta.mic_gain_db);
  esp_http_client_set_header(client, "X-Mic-Gain-Db", buf);
  snprintf(buf, sizeof(buf), "%u", static_cast<unsigned>(meta.cutoff_u8));
  esp_http_client_set_header(client, "X-Cutoff-U8", buf);
  snprintf(buf, sizeof(buf), "%u", static_cast<unsigned>(meta.pre_roll_ms));
  esp_http_client_set_header(client, "X-Pre-Roll-Ms", buf);
  snprintf(buf, sizeof(buf), "%u", static_cast<unsigned>(meta.tail_ms));
  esp_http_client_set_header(client, "X-Tail-Ms", buf);
  snprintf(buf, sizeof(buf), "%u", static_cast<unsigned>(meta.duration_ms));
  esp_http_client_set_header(client, "X-Duration-Ms", buf);
  snprintf(buf, sizeof(buf), "%08x", static_cast<unsigned>(meta.boot_session));
  esp_http_client_set_header(client, "X-Boot-Session", buf);
  snprintf(buf, sizeof(buf), "%u", static_cast<unsigned>(meta.trigger_seq));
  esp_http_client_set_header(client, "X-Trigger-Seq", buf);
  snprintf(buf, sizeof(buf), "%u", static_cast<unsigned>(meta.uptime_ms));
  esp_http_client_set_header(client, "X-Uptime-Ms", buf);

  const uint32_t t_start = millis();
  esp_err_t err = esp_http_client_open(client, static_cast<int>(total_len));
  if (err != ESP_OK) {
    ESP_LOGW(TAG, "HTTP open failed for trigger #%u: %s",
             static_cast<unsigned>(meta.trigger_seq), esp_err_to_name(err));
    esp_http_client_cleanup(client);
    return false;
  }

  bool write_ok = true;
  if (epoch != this->upload_epoch_ ||
      esp_http_client_write(client, reinterpret_cast<const char *>(wav_hdr), sizeof(wav_hdr)) !=
          static_cast<int>(sizeof(wav_hdr))) {
    write_ok = false;
  }

  size_t sent = 0;
  while (write_ok && sent < pcm_bytes && epoch == this->upload_epoch_) {
    const size_t chunk = std::min(HTTP_WRITE_CHUNK, pcm_bytes - sent);
    const int written =
        esp_http_client_write(client, reinterpret_cast<const char *>(pcm + sent), static_cast<int>(chunk));
    if (written <= 0) {
      write_ok = false;
      break;
    }
    sent += static_cast<size_t>(written);
  }

  bool success = false;
  if (write_ok && sent == pcm_bytes && epoch == this->upload_epoch_) {
    esp_http_client_fetch_headers(client);
    const int status = esp_http_client_get_status_code(client);
    char resp_buf[192];
    int rlen = esp_http_client_read(client, resp_buf, sizeof(resp_buf) - 1);
    if (rlen > 0) {
      resp_buf[rlen] = '\0';
    } else {
      resp_buf[0] = '\0';
    }
    const uint32_t elapsed = millis() - t_start;
    if (status == 200 || status == 201) {
      ESP_LOGI(TAG, "Uploaded trigger #%u (%u B in %u ms) -> HTTP %d",
               static_cast<unsigned>(meta.trigger_seq),
               static_cast<unsigned>(total_len),
               static_cast<unsigned>(elapsed),
               status);
      success = true;
    } else {
      ESP_LOGW(TAG, "Upload trigger #%u rejected -> HTTP %d (%s)",
               static_cast<unsigned>(meta.trigger_seq), status, resp_buf);
    }
  } else {
    ESP_LOGW(TAG, "HTTP write interrupted for trigger #%u at %u/%u B",
             static_cast<unsigned>(meta.trigger_seq),
             static_cast<unsigned>(sent),
             static_cast<unsigned>(pcm_bytes));
  }

  esp_http_client_close(client);
  esp_http_client_cleanup(client);
  return success;
}

}  // namespace esphome::wake_audio_upload
