package command

import (
	"math"
	"testing"
	"time"
)

func TestParseInt(t *testing.T) {
	valid := map[string]int64{
		"0": 0, "1": 1, "-1": -1, "42": 42, "-42": -42,
		"9223372036854775807":  math.MaxInt64,
		"-9223372036854775808": math.MinInt64,
	}
	for in, want := range valid {
		if got, ok := parseInt([]byte(in)); !ok || got != want {
			t.Errorf("parseInt(%q) = %d, %v; want %d, true", in, got, ok, want)
		}
	}
	// None of these is an integer for Redis.
	invalid := []string{
		"", "+1", "01", "007", "-0", "-01", " 1", "1 ", "1.5", "1e3", "abc", "0x10", "--1", "-",
		"9223372036854775808",  // MaxInt64 + 1
		"-9223372036854775809", // MinInt64 - 1
		"123456789012345678901",
	}
	for _, in := range invalid {
		if got, ok := parseInt([]byte(in)); ok {
			t.Errorf("parseInt(%q) = %d, true; want false", in, got)
		}
	}
}

func TestEqualFold(t *testing.T) {
	for _, in := range []string{"ex", "EX", "Ex", "eX"} {
		if !equalFold([]byte(in), "ex") {
			t.Errorf("equalFold(%q, ex) = false", in)
		}
	}
	for _, in := range []string{"e", "exx", "", "px", "e\x00"} {
		if equalFold([]byte(in), "ex") {
			t.Errorf("equalFold(%q, ex) = true", in)
		}
	}
}

func TestMulDuration(t *testing.T) {
	if d, ok := mulDuration(10, time.Second); !ok || d != 10*time.Second {
		t.Errorf("10s = %v, %v", d, ok)
	}
	if _, ok := mulDuration(math.MaxInt64, time.Second); ok {
		t.Error("MaxInt64 seconds must overflow")
	}
	if _, ok := mulDuration(math.MinInt64, time.Millisecond); ok {
		t.Error("MinInt64 milliseconds must overflow")
	}
	if d, ok := mulDuration(-5, time.Second); !ok || d != -5*time.Second {
		t.Errorf("-5s = %v, %v", d, ok)
	}
}

func TestResolveExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	if at, ok := resolveExpiry(now, 10, time.Second, false); !ok || !at.Equal(now.Add(10*time.Second)) {
		t.Errorf("relative seconds: %v %v", at, ok)
	}
	if at, ok := resolveExpiry(now, 250, time.Millisecond, false); !ok || !at.Equal(now.Add(250*time.Millisecond)) {
		t.Errorf("relative ms: %v %v", at, ok)
	}
	if at, ok := resolveExpiry(now, 1893456000, time.Second, true); !ok || at.Unix() != 1893456000 {
		t.Errorf("absolute seconds: %v %v", at, ok)
	}
	if at, ok := resolveExpiry(now, 1893456000123, time.Millisecond, true); !ok || at.UnixMilli() != 1893456000123 {
		t.Errorf("absolute ms: %v %v", at, ok)
	}
	for name, f := range map[string]func() (time.Time, bool){
		"relative overflow":   func() (time.Time, bool) { return resolveExpiry(now, math.MaxInt64, time.Second, false) },
		"absolute huge s":     func() (time.Time, bool) { return resolveExpiry(now, math.MaxInt64, time.Second, true) },
		"absolute huge ms":    func() (time.Time, bool) { return resolveExpiry(now, math.MaxInt64, time.Millisecond, true) },
		"absolute very neg s": func() (time.Time, bool) { return resolveExpiry(now, math.MinInt64, time.Second, true) },
	} {
		if _, ok := f(); ok {
			t.Errorf("%s: expected ok=false", name)
		}
	}
}

func TestTTLRounding(t *testing.T) {
	cases := []struct {
		d       time.Duration
		seconds int64
		millis  int64
	}{
		{59900 * time.Millisecond, 60, 59900}, // nearest, not truncated
		{59400 * time.Millisecond, 59, 59400},
		{1500 * time.Millisecond, 2, 1500},
		{400 * time.Millisecond, 0, 400},
		{10 * time.Second, 10, 10000},
	}
	for _, tc := range cases {
		if got := ttlSeconds(tc.d); got != tc.seconds {
			t.Errorf("ttlSeconds(%v) = %d, want %d", tc.d, got, tc.seconds)
		}
		if got := ttlMillis(tc.d); got != tc.millis {
			t.Errorf("ttlMillis(%v) = %d, want %d", tc.d, got, tc.millis)
		}
	}
}
