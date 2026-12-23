package snmp

import "testing"

func TestFieldNonStandardConvertInt64(t *testing.T) {
	for value, want := range map[string]int64{
		"":      0,
		"42":    42,
		"5k":    5 << 10,
		"5KB":   5 << 10,
		"2m":    2 << 20,
		"2MB":   2 << 20,
		"3g":    3 << 30,
		"3GB":   3 << 30,
		"4t":    4 << 40,
		"4TB":   4 << 40,
		"g":     0,
		"1g2gb": 0,
		"bad":   0,
	} {
		if got := fieldNonStandardConvertInt64(value); got != want {
			t.Errorf("fieldNonStandardConvertInt64(%q) = %d, want %d", value, got, want)
		}
	}
}
