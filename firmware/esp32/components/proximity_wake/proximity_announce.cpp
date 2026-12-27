#include "proximity_wake.h"

#ifdef USE_PROXIMITY_WAKE_WS

#include <algorithm>
#include <cstring>

#include "esphome/core/hal.h"
#include "esphome/core/log.h"

namespace esphome::proximity_wake {

static constexpr char ANNOUNCE_TAG[] = "proximity_wake";

void ProximityWake::send_announce_ack_(const char *announce_id, const char *status) {
  if (!this->ws_connected() || announce_id == nullptr || *announce_id == '\0') {
    return;
  }
  this->send_("announce_ack", [&](JsonObject root) {
    root["announce_id"] = announce_id;
    root["status"] = status;
  });
}

void ProximityWake::finish_announce_(const char *status) {
  if (this->phase_ != Phase::ANNOUNCING) {
    return;
  }
  const std::string id = this->announce_id_;
  this->send_announce_ack_(id.c_str(), status);
  this->clear_turn_();
  this->turn_idle_.trigger();
}

bool ProximityWake::check_announce_timeout_(uint32_t now) {
  if (this->phase_ != Phase::ANNOUNCING) {
    return false;
  }
  if (static_cast<uint32_t>(now - this->announce_last_activity_ms_) < ANNOUNCE_INACTIVITY_TIMEOUT_MS) {
    return false;
  }
  ESP_LOGW(ANNOUNCE_TAG, "Announcement %s timed out waiting for %s",
           this->announce_id_.c_str(), this->turn_done_ ? "playback drain" : "announce_end");
  this->finish_announce_("failed");
  return true;
}

void ProximityWake::handle_announce_message_(std::string_view type, JsonObject root) {
  const char *id = root["announce_id"] | "";
  if (type == "announce_start") {
    if (*id == '\0') {
      return;
    }
    if (this->is_active()) {
      ESP_LOGD(ANNOUNCE_TAG, "Rejecting announcement %s: node is busy", id);
      this->send_announce_ack_(id, "busy");
      return;
    }
    const int volume_pct = std::clamp(root["volume_pct"] | 100, 1, 100);
    this->phase_ = Phase::ANNOUNCING;
    this->announce_id_ = id;
    this->active_generation_ = 0;
    this->turn_done_ = false;
    this->announce_last_activity_ms_ = millis();
    if (volume_pct < 100 && this->speaker_ != nullptr) {
      this->saved_volume_ = this->speaker_->get_volume();
      this->saved_volume_valid_ = true;
      this->speaker_->set_volume(this->saved_volume_ * (static_cast<float>(volume_pct) / 100.0f));
    }
    const char *cue = root["cue"] | "";
    if (*cue != '\0') {
      this->queue_local_cue_(cue, 0);
    }
    this->announce_start_.trigger();
    return;
  }
  if (this->phase_ != Phase::ANNOUNCING || this->announce_id_ != id) {
    return;
  }
  if (type == "announce_audio" && !this->turn_done_) {
    this->queue_playback_(root, 0);
    if (this->phase_ == Phase::ANNOUNCING) {
      this->announce_last_activity_ms_ = millis();
    }
  } else if (type == "announce_end") {
    if (root["cancelled"] | false) {
      this->clear_turn_();
      this->turn_idle_.trigger();
      return;
    }
    this->turn_done_ = true;
    this->announce_last_activity_ms_ = millis();
    if (this->playback_.empty() && !this->playback_open_ && !this->played_audio_) {
      this->finish_announce_("failed");
    }
  }

}

}  // namespace esphome::proximity_wake

#endif
