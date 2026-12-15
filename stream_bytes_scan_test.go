package jsonpath

import (
	"math/bits"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestStringSpecial checks the SWAR mask used by scanJSONString: the lowest set
// bit must be at the offset of the first byte that needs per-byte handling.
func TestStringSpecial(t *testing.T) {
	x := uint64(0x9e3779b97f4a7c15)
	for range 100000 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		w := x
		want := -1
		for k := range 8 {
			c := byte(w >> (8 * k))
			if c == '"' || c == '\\' || c < 0x20 || c >= 0x80 {
				want = k
				break
			}
		}
		got := -1
		if m := stringSpecial(w); m != 0 {
			got = bits.TrailingZeros64(m) >> 3
		}
		if got != want {
			t.Fatalf("stringSpecial(%#016x) reports %d, want %d", w, got, want)
		}
	}
}

// TestScanJSONStringAgainstReference checks the eight-byte-at-a-time scanner
// against a byte-at-a-time reference on strings whose special bytes sit at
// every offset, including around the word boundary.
func TestScanJSONStringAgainstReference(t *testing.T) {
	inputs := []string{
		`""`, `"abc"`, `"a"`, `"a\"b"`, `"\\"`, `"\/"`, `"\b\f\n\r\t"`,
		`"\u00e9"`, `"\ud83d\ude00"`, `"\ud83d"`, `"\ud83dx"`, `"\udc00"`,
		`"\ud83d\u0041"`, `"\ud83d\ud83d"`, `"\u00zz"`, `"\q"`, `"\u12"`,
		`"héllo"`, `"日本語"`, `"` + "\x00" + `"`, `"a` + "\x01" + `b"`,
		`"abc`, `"`, `"\`, `"\u`, `"\ud83d\udc00"`,
	}
	// Put a quote, a backslash, a control byte and a non-ASCII byte at each
	// offset of a short string, so the scanner's word boundary is exercised.
	for k := range 24 {
		for _, special := range []string{`"`, `\`, "\x00", "\xc3\xa9"} {
			body := make([]byte, 0, k+8)
			body = append(body, '"')
			body = append(body, []byte("aaaaaaaaaaaaaaaaaaaaaaaa")[:k]...)
			body = append(body, special...)
			body = append(body, []byte("bbbbbbbbbbbbbbbbbbbb")...)
			body = append(body, '"')
			inputs = append(inputs, string(body))
		}
	}
	for _, s := range inputs {
		data := []byte(s)
		for start := range data {
			gotEnd, gotEsc, gotOK := scanJSONString(data, start)
			wantEnd, wantEsc, wantOK := scanJSONStringReference(data, start)
			if gotEnd != wantEnd || gotEsc != wantEsc || gotOK != wantOK {
				t.Fatalf("scanJSONString(%q, %d) = (%d, %t, %t), want (%d, %t, %t)",
					s, start, gotEnd, gotEsc, gotOK, wantEnd, wantEsc, wantOK)
			}
		}
	}
}

// TestScanJSONStringRandom compares both scanners on random byte strings.
func TestScanJSONStringRandom(t *testing.T) {
	x := uint64(0x243f6a8885a308d3)
	for range 20000 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		n := int(x % 40)
		b := make([]byte, n+2)
		b[0] = '"'
		for i := 1; i <= n; i++ {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			// Bias the alphabet towards the bytes that matter.
			b[i] = byte("abc\"\\\x00\x01\x1fé\xe9"[x%uint64(len("abc\"\\\x00\x01\x1fé\xe9"))])
		}
		b[n+1] = '"'
		gotEnd, gotEsc, gotOK := scanJSONString(b, 0)
		wantEnd, wantEsc, wantOK := scanJSONStringReference(b, 0)
		if gotEnd != wantEnd || gotEsc != wantEsc || gotOK != wantOK {
			t.Fatalf("scanJSONString(%q) = (%d, %t, %t), want (%d, %t, %t)",
				b, gotEnd, gotEsc, gotOK, wantEnd, wantEsc, wantOK)
		}
	}
}

// scanJSONStringReference is the byte-at-a-time implementation that the SWAR
// scanner replaced, kept to check the fast one against.
func scanJSONStringReference(data []byte, start int) (end int, escaped, ok bool) {
	if start >= len(data) || data[start] != '"' {
		return start, false, false
	}
	nonASCII := false
	for i := start + 1; i < len(data); i++ {
		c := data[i]
		switch {
		case c == '"':
			if nonASCII && !utf8.Valid(data[start+1:i]) {
				return start, false, false
			}
			return i + 1, escaped, true
		case c == '\\':
			escaped = true
			i++
			if i >= len(data) {
				return start, false, false
			}
			switch data[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				value, valid := scanHex4(data, i+1)
				if !valid {
					return start, false, false
				}
				switch {
				case value >= 0xd800 && value <= 0xdbff:
					if i+10 >= len(data) || data[i+5] != '\\' || data[i+6] != 'u' {
						return start, false, false
					}
					low, valid := scanHex4(data, i+7)
					if !valid || low < 0xdc00 || low > 0xdfff {
						return start, false, false
					}
					i += 10
				case value >= 0xdc00 && value <= 0xdfff:
					return start, false, false
				default:
					i += 4
				}
			default:
				return start, false, false
			}
		case c < 0x20:
			return start, false, false
		case c >= 0x80:
			nonASCII = true
		}
	}
	return start, false, false
}

// TestDuplicateNameBloom checks that the duplicate-name bloom filter never
// misses a duplicate: the scan it skips must only run for names that may
// already have been recorded.
func TestDuplicateNameBloom(t *testing.T) {
	pool := []string{
		"", "a", "b", "id", "aa", "ab", "ba", "name", "tags", "price",
		strings.Repeat("x", 8), strings.Repeat("y", 64), "k1", "k2", "k3",
	}
	x := uint64(0x13198a2e03707344)
	for range 20000 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		n := int(x%100) + 1
		var keys []string
		var members []Member
		var namesS, namesM map[string]struct{}
		var bloomS, bloomM uint64
		seen := map[string]bool{}
		for range n {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			key := pool[x%uint64(len(pool))]
			want := seen[key]
			if got := duplicateStrings(keys, key, &namesS, &bloomS); got != want {
				t.Fatalf("duplicateStrings(%v, %q) = %t, want %t", keys, key, got, want)
			}
			if got := duplicateName(members, key, &namesM, &bloomM); got != want {
				t.Fatalf("duplicateName(%d names, %q) = %t, want %t", len(members), key, got, want)
			}
			if want {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
			members = append(members, Member{Name: key, Value: nullValue})
		}
	}
}
