#pragma once
#include <cstddef>
#include <cstdint>

inline int mbedtls_base64_decode(unsigned char *dst, size_t dlen, size_t *olen,
                                 const unsigned char *src, size_t slen) {
  auto val = [](unsigned char c) -> int {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == '+') return 62;
    if (c == '/') return 63;
    return -1;
  };
  size_t out = 0;
  uint32_t buf = 0;
  int bits = 0;
  for (size_t i = 0; i < slen; ++i) {
    if (src[i] == '=' || src[i] == ' ' || src[i] == '\n' || src[i] == '\r') {
      continue;
    }
    int v = val(src[i]);
    if (v < 0) return -1;
    buf = (buf << 6) | static_cast<uint32_t>(v);
    bits += 6;
    if (bits >= 8) {
      bits -= 8;
      if (out < dlen && dst != nullptr) {
        dst[out] = static_cast<unsigned char>((buf >> bits) & 0xFF);
      }
      ++out;
    }
  }
  *olen = out;
  return (out <= dlen) ? 0 : -2;
}
