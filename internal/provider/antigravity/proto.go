package antigravity

import (
	"time"
	"unicode/utf8"
)

// Antigravity stores what it knows about a conversation as protocol buffer
// messages, and publishes no schema for them. This file reads the wire format
// without one: a message is a list of numbered fields, each a number, or a run
// of bytes that is text or another message. Which field means what was worked
// out from real conversations and is stated where each is read.
//
// Nothing here guesses. A blob that does not decode cleanly yields no fields,
// and the caller treats the record it came from as one it cannot read.

// field is one numbered field of a message.
type field struct {
	number uint64
	// value holds a varint field; bytes a length-delimited one — text, or a
	// nested message. Fixed-width fields are skipped: nothing read here is
	// stored in one.
	value uint64
	bytes []byte
	isLen bool
}

// message is a decoded message: its fields in the order they were written.
type message []field

// decode reads one message. It reports false for bytes that are not a
// well-formed message, which is how a text field is told from a nested one.
func decode(data []byte) (message, bool) {
	fields := make(message, 0, 8)
	for len(data) > 0 {
		tag, n := uvarint(data)
		if n == 0 {
			return nil, false
		}
		data = data[n:]
		number, wire := tag>>3, tag&7
		if number == 0 {
			return nil, false
		}
		switch wire {
		case 0:
			value, n := uvarint(data)
			if n == 0 {
				return nil, false
			}
			data = data[n:]
			fields = append(fields, field{number: number, value: value})
		case 1:
			if len(data) < 8 {
				return nil, false
			}
			data = data[8:]
		case 2:
			length, n := uvarint(data)
			if n == 0 || length > uint64(len(data)-n) {
				return nil, false
			}
			data = data[n:]
			fields = append(fields, field{number: number, bytes: data[:length], isLen: true})
			data = data[length:]
		case 5:
			if len(data) < 4 {
				return nil, false
			}
			data = data[4:]
		default:
			return nil, false
		}
	}
	return fields, true
}

// uvarint reads a base-128 varint and how many bytes it took; zero bytes
// means it was cut short or runs past 64 bits.
func uvarint(data []byte) (uint64, int) {
	var value uint64
	for i := 0; i < len(data) && i < 10; i++ {
		b := data[i]
		if i == 9 && b > 1 {
			return 0, 0
		}
		value |= uint64(b&0x7f) << (7 * uint(i))
		if b&0x80 == 0 {
			return value, i + 1
		}
	}
	return 0, 0
}

// uint returns the last varint field with this number: a field written twice
// holds its latest value.
func (m message) uint(number uint64) uint64 {
	for i := len(m) - 1; i >= 0; i-- {
		if m[i].number == number && !m[i].isLen {
			return m[i].value
		}
	}
	return 0
}

// raw returns the first length-delimited field with this number.
func (m message) raw(number uint64) []byte {
	for _, f := range m {
		if f.number == number && f.isLen {
			return f.bytes
		}
	}
	return nil
}

// has reports whether the message carries the field at all.
func (m message) has(number uint64) bool {
	for _, f := range m {
		if f.number == number {
			return true
		}
	}
	return false
}

// text returns the field as text, or nothing when it is not valid UTF-8.
func (m message) text(number uint64) string {
	data := m.raw(number)
	if !utf8.Valid(data) {
		return ""
	}
	return string(data)
}

// sub decodes the field as a nested message. A missing or malformed field is
// an empty message, so a chain of sub calls needs no checks along the way.
func (m message) sub(number uint64) message {
	data := m.raw(number)
	if len(data) == 0 {
		return nil
	}
	nested, ok := decode(data)
	if !ok {
		return nil
	}
	return nested
}

// each calls fn with every length-delimited field of this number, for fields
// that repeat.
func (m message) each(number uint64, fn func(data []byte)) {
	for _, f := range m {
		if f.number == number && f.isLen {
			fn(f.bytes)
		}
	}
}

// time reads the field as a google.protobuf.Timestamp: seconds in field 1,
// nanoseconds in field 2. The zero time means there was none.
func (m message) time(number uint64) time.Time {
	stamp := m.sub(number)
	seconds := stamp.uint(1)
	if seconds == 0 || seconds > 1<<40 {
		return time.Time{}
	}
	nanos := stamp.uint(2)
	if nanos > 999_999_999 {
		nanos = 0
	}
	return time.Unix(int64(seconds), int64(nanos)).UTC()
}

// packedUints reads a repeated integer field, which is written either one
// field per value or as all the values packed into one run of bytes.
func (m message) packedUints(number uint64) []uint64 {
	values := make([]uint64, 0)
	for _, f := range m {
		if f.number != number {
			continue
		}
		if !f.isLen {
			values = append(values, f.value)
			continue
		}
		data := f.bytes
		for len(data) > 0 {
			value, n := uvarint(data)
			if n == 0 {
				break
			}
			values = append(values, value)
			data = data[n:]
		}
	}
	return values
}
