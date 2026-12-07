package domain

import (
	"crypto/rand"
	"encoding/binary"
	"sync"
	"time"
)

const (
	ulidAlphabet  = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	maxULIDMillis = 1<<48 - 1
)

var ulidState = struct {
	sync.Mutex
	millis  int64
	entropy [10]byte
}{millis: -1}

// NewULID returns a Crockford Base32 ULID. IDs increase even when the clock
// repeats or moves backward. It panics if now is outside the ULID timestamp range.
func NewULID(now time.Time) string {
	millis := now.UnixMilli()
	if millis < 0 || millis > maxULIDMillis {
		panic("ULID timestamp out of range")
	}

	value := nextULIDBytes(millis)
	var encoded [26]byte
	var buffer uint16
	bits := 2 // ULID's 26 digits carry two leading zero bits before the 128-bit value.
	i := 0
	for _, b := range value {
		buffer = buffer<<8 | uint16(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			encoded[i] = ulidAlphabet[(buffer>>bits)&31]
			i++
		}
	}
	return string(encoded[:])
}

func nextULIDBytes(millis int64) [16]byte {
	ulidState.Lock()
	defer ulidState.Unlock()

	if millis <= ulidState.millis {
		millis = ulidState.millis
		i := len(ulidState.entropy) - 1
		for i >= 0 && ulidState.entropy[i] == 0xff {
			i--
		}
		if i >= 0 {
			ulidState.entropy[i]++
			clear(ulidState.entropy[i+1:])
		} else {
			// Use the next logical millisecond rather than wrapping the entropy.
			if millis == maxULIDMillis {
				panic("ULID space exhausted")
			}
			millis++
		}
	}
	if millis > ulidState.millis {
		rand.Read(ulidState.entropy[:])
		ulidState.millis = millis
	}

	var value [16]byte
	binary.BigEndian.PutUint64(value[:8], uint64(millis)<<16)
	copy(value[6:], ulidState.entropy[:])
	return value
}

// NewID returns a ULID prefixed with prefix and an underscore when prefix is non-empty.
func NewID(prefix string) string {
	id := NewULID(time.Now())
	if prefix == "" {
		return id
	}
	return prefix + "_" + id
}
