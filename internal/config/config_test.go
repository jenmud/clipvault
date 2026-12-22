package config

import "testing"

func TestSize(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "200GB": 200 << 30, "1.5 tb": 3 << 39, "500M": 500 << 20, "1024": 1024, "7b": 7} {
		if got, err := size(in); err != nil || got != want {
			t.Errorf("%q: %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "lots", "-5GB", "5G5", "GB", "NaN", "9999999TB"} {
		if got, err := size(in); err == nil {
			t.Errorf("%q accepted as %d", in, got)
		}
	}
}
