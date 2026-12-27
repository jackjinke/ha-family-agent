#pragma once
#include <functional>
#include <vector>

namespace esphome {
template <typename... Ts>
class Trigger {
 public:
  void add_callback(std::function<void(Ts...)> cb) { this->cbs_.push_back(std::move(cb)); }
  void trigger(Ts... args) {
    for (auto &cb : this->cbs_) {
      cb(args...);
    }
  }

 private:
  std::vector<std::function<void(Ts...)>> cbs_;
};
}  // namespace esphome
