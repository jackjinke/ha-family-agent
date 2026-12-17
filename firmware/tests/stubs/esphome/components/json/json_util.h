#pragma once
#include <cctype>
#include <cstdint>
#include <cstdlib>
#include <functional>
#include <map>
#include <string>
#include <string_view>
#include <type_traits>
#include <vector>

struct JsonArray {
  std::vector<std::string> *items{nullptr};
  void add(const std::string &s) {
    if (this->items != nullptr) this->items->push_back(s);
  }
};

struct JsonVal {
  enum Kind { NIL, STR, NUM, BOOL, ARR } kind{NIL};
  std::string s;
  double n{0};
  bool b{false};
  std::vector<std::string> arr;
};

struct JsonRef {
  JsonVal *v{nullptr};
  bool isNull() const { return this->v == nullptr || this->v->kind == JsonVal::NIL; }
  template <typename T>
  bool is() const {
    if (this->isNull()) return false;
    if constexpr (std::is_same_v<T, bool>) return this->v->kind == JsonVal::BOOL;
    if constexpr (std::is_arithmetic_v<T>) return this->v->kind == JsonVal::NUM;
    return this->v->kind == JsonVal::STR;
  }
  template <typename T>
  T as() const {
    if constexpr (std::is_same_v<T, bool>) {
      return this->b_or(false);
    } else if constexpr (std::is_arithmetic_v<T>) {
      return static_cast<T>(this->isNull() ? 0 : this->v->n);
    } else {
      return this->str_or("");
    }
  }
  bool b_or(bool d) const { return (this->v && this->v->kind == JsonVal::BOOL) ? this->v->b : d; }
  const char *str_or(const char *d) const {
    return (this->v && this->v->kind == JsonVal::STR) ? this->v->s.c_str() : d;
  }
  const char *operator|(const char *d) const { return this->str_or(d); }
  bool operator|(bool d) const { return this->b_or(d); }
  template <typename T, std::enable_if_t<std::is_arithmetic_v<T> && !std::is_same_v<T, bool>, int> = 0>
  T operator|(T d) const {
    return (this->v && this->v->kind == JsonVal::NUM) ? static_cast<T>(this->v->n) : d;
  }
  JsonRef &operator=(const char *x) {
    this->v->kind = JsonVal::STR;
    this->v->s = x ? x : "";
    return *this;
  }
  JsonRef &operator=(const std::string &x) {
    this->v->kind = JsonVal::STR;
    this->v->s = x;
    return *this;
  }
  JsonRef &operator=(bool x) {
    this->v->kind = JsonVal::BOOL;
    this->v->b = x;
    return *this;
  }
  template <typename T, std::enable_if_t<std::is_arithmetic_v<T> && !std::is_same_v<T, bool>, int> = 0>
  JsonRef &operator=(T x) {
    this->v->kind = JsonVal::NUM;
    this->v->n = static_cast<double>(x);
    return *this;
  }
  template <typename T>
  JsonArray to() {
    this->v->kind = JsonVal::ARR;
    return JsonArray{&this->v->arr};
  }
};

struct JsonObject {
  std::map<std::string, JsonVal> *map{nullptr};
  bool readonly{false};
  JsonRef operator[](const char *k) {
    if (this->map == nullptr) return JsonRef{nullptr};
    if (this->readonly) {
      auto it = this->map->find(k);
      return JsonRef{it == this->map->end() ? nullptr : &it->second};
    }
    return JsonRef{&(*this->map)[k]};
  }
};

namespace esphome::json {
using json_build_t = std::function<void(JsonObject)>;

inline std::string build_json(const json_build_t &fn) {
  std::map<std::string, JsonVal> m;
  fn(JsonObject{&m, false});
  std::string out = "{";
  bool first = true;
  for (const auto &[k, v] : m) {
    if (!first) out += ",";
    first = false;
    out += "\"" + k + "\":";
    switch (v.kind) {
      case JsonVal::STR: out += "\"" + v.s + "\""; break;
      case JsonVal::BOOL: out += v.b ? "true" : "false"; break;
      case JsonVal::NUM: out += std::to_string(static_cast<long long>(v.n)); break;
      case JsonVal::ARR:
        out += "[";
        for (size_t i = 0; i < v.arr.size(); ++i) {
          if (i) out += ",";
          out += "\"" + v.arr[i] + "\"";
        }
        out += "]";
        break;
      default: out += "null"; break;
    }
  }
  out += "}";
  return out;
}

inline bool parse_json(const uint8_t *data, size_t size, const std::function<bool(JsonObject)> &fn) {
  std::string_view sv(reinterpret_cast<const char *>(data), size);
  size_t i = 0;
  auto skip = [&]() {
    while (i < sv.size() && std::isspace(static_cast<unsigned char>(sv[i]))) ++i;
  };
  auto read_str = [&](std::string &out) -> bool {
    skip();
    if (i >= sv.size() || sv[i] != '"') return false;
    ++i;
    out.clear();
    while (i < sv.size() && sv[i] != '"') {
      if (sv[i] == '\\' && i + 1 < sv.size()) ++i;
      out.push_back(sv[i++]);
    }
    if (i >= sv.size()) return false;
    ++i;
    return true;
  };
  skip();
  if (i >= sv.size() || sv[i] != '{') return false;
  ++i;
  std::map<std::string, JsonVal> m;
  while (true) {
    skip();
    if (i >= sv.size()) return false;
    if (sv[i] == '}') {
      ++i;
      break;
    }
    std::string key;
    if (!read_str(key)) return false;
    skip();
    if (i >= sv.size() || sv[i] != ':') return false;
    ++i;
    skip();
    JsonVal val;
    if (i < sv.size() && sv[i] == '"') {
      val.kind = JsonVal::STR;
      if (!read_str(val.s)) return false;
    } else if (sv.substr(i, 4) == "true") {
      val.kind = JsonVal::BOOL;
      val.b = true;
      i += 4;
    } else if (sv.substr(i, 5) == "false") {
      val.kind = JsonVal::BOOL;
      val.b = false;
      i += 5;
    } else if (sv.substr(i, 4) == "null") {
      val.kind = JsonVal::NIL;
      i += 4;
    } else {
      char *end = nullptr;
      std::string tmp(sv.substr(i));
      val.n = std::strtod(tmp.c_str(), &end);
      if (end == tmp.c_str()) return false;
      val.kind = JsonVal::NUM;
      i += static_cast<size_t>(end - tmp.c_str());
    }
    m[std::move(key)] = std::move(val);
    skip();
    if (i < sv.size() && sv[i] == ',') {
      ++i;
      continue;
    }
    if (i < sv.size() && sv[i] == '}') {
      ++i;
      break;
    }
    return false;
  }
  return fn(JsonObject{&m, true});
}
}  // namespace esphome::json
